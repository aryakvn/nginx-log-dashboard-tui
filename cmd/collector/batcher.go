package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"time"

	"nginxloganalytics/internal/chclient"
)

// batch is one insert unit. Its rows and token never change once sealed, so a
// retry of an insert that did succeed is recognised by ClickHouse and skipped.
type batch struct {
	rows  [][]byte              // marshalled JSONEachRow lines
	token string                // insert_deduplication_token
	pos   map[string]fileOffset // file mode: newest position per file, saved once rows are stored
}

// batcher groups parsed rows into batches of cfg.BatchSize (or whatever arrived
// within cfg.FlushInterval) and inserts them one at a time in the background,
// so rows keep draining while ClickHouse is slow or down. Failed batches stay
// queued and are retried on the next tick. When the queue backs up:
//
//	udp  — the oldest batches beyond cfg.QueueLimit rows are dropped and counted
//	file — intake pauses; the log file itself is the durable queue
func batcher(ctx context.Context, rows <-chan item, ch *chclient.Client, cfg Config, stats *Stats) {
	var (
		cur      [][]byte              // rows not sealed into a batch yet
		curPos   map[string]fileOffset // positions reached by cur and the lines skipped since
		queue    []batch               // oldest first; queue[0] is being inserted while inflight
		queued   int                   // rows in queue
		inflight bool
		seq      int
	)
	done := make(chan error, 1)
	var id [8]byte
	_, _ = rand.Read(id[:])
	run := hex.EncodeToString(id[:]) // keeps tokens unique across restarts and collectors

	seal := func() {
		if len(cur) == 0 && len(curPos) == 0 { // positions alone still make a (rowless) batch
			return
		}
		seq++
		queue = append(queue, batch{cur, fmt.Sprintf("%s-%d", run, seq), curPos})
		queued += len(cur)
		cur, curPos = nil, nil
	}
	remove := func(i int) int {
		n := len(queue[i].rows)
		queue = slices.Delete(queue, i, i+1)
		queued -= n
		return n
	}
	send := func() {
		if inflight || len(queue) == 0 || ctx.Err() != nil { // shutting down: final flush sends it
			return
		}
		inflight = true
		b := queue[0]
		go func() {
			insertCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
			defer cancel()
			done <- ch.InsertJSONEachRow(insertCtx, cfg.CHTable, b.rows, b.token, 5)
		}()
	}
	finish := func(err error) {
		inflight = false
		if err != nil {
			log.Printf("insert failed (%d rows, %d queued): %v — will retry", len(queue[0].rows), queued, err)
			stats.flushErrors.Add(1)
			return
		}
		saveOffsets(queue[0].pos, cfg.OffsetsFile)
		stats.inserted.Add(int64(remove(0)))
	}

	ticker := time.NewTicker(cfg.FlushInterval)
	defer ticker.Stop()
	stop := ctx.Done()

	for {
		in := rows
		if cfg.Mode == "file" && len(queue) >= 2 && ctx.Err() == nil {
			in = nil
		}
		select {
		case it, ok := <-in:
			if !ok { // shutdown: everything upstream has drained
				if inflight {
					finish(<-done)
				}
				seal()
				finalFlush(queue, ch, cfg, stats)
				return
			}
			if it.path != "" {
				if curPos == nil {
					curPos = map[string]fileOffset{}
				}
				curPos[it.path] = it.pos
			}
			if it.row == nil {
				continue
			}
			b, err := json.Marshal(it.row)
			if err != nil {
				stats.parseErrors.Add(1)
				continue
			}
			cur = append(cur, b)
			if len(cur) < cfg.BatchSize {
				continue
			}
			seal()
			send()
			for cfg.Mode != "file" && queued > cfg.QueueLimit {
				oldest := 0
				if inflight {
					oldest = 1
				}
				if oldest >= len(queue) {
					break
				}
				n := remove(oldest)
				stats.dropped.Add(int64(n))
				log.Printf("queue overflow: dropped %d oldest rows", n)
			}
		case err := <-done:
			finish(err)
			if err == nil {
				send()
			}
		case <-ticker.C:
			if len(queue) == 0 { // during a backlog let cur fill up instead of queuing slivers
				seal()
			}
			send()
		case <-stop: // wake up so a paused intake resumes and drains
			stop = nil
		}
	}
}

// finalFlush sends what is left with a fresh context, since the main one is
// already cancelled. It gives up at the first batch that cannot be inserted.
func finalFlush(queue []batch, ch *chclient.Client, cfg Config, stats *Stats) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for i, b := range queue {
		err := ch.InsertJSONEachRow(ctx, cfg.CHTable, b.rows, b.token, 3)
		if err == nil {
			saveOffsets(b.pos, cfg.OffsetsFile)
			stats.inserted.Add(int64(len(b.rows)))
			continue
		}
		lost := 0
		for _, r := range queue[i:] {
			lost += len(r.rows)
		}
		if cfg.Mode == "file" {
			log.Printf("final flush failed (%d rows will be read again after a restart): %v", lost, err)
			return
		}
		stats.dropped.Add(int64(lost))
		log.Printf("final flush failed (%d rows dropped): %v", lost, err)
		return
	}
}
