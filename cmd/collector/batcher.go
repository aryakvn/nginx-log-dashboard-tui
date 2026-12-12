package main

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"nginxloganalytics/internal/chclient"
	"nginxloganalytics/internal/nginxlog"
)

// batcher accumulates parsed rows and flushes them to ClickHouse in
// JSONEachRow batches of cfg.BatchSize or every cfg.FlushInterval, whichever
// comes first. On insert failure the batch is re-queued (bounded by
// cfg.QueueLimit; oldest batches are dropped and counted when overloaded so
// the collector never OOMs during a ClickHouse outage).
func batcher(ctx context.Context, rows <-chan *nginxlog.Row, ch *chclient.Client, cfg Config, stats *Stats) {
	var pending [][]byte // marshalled JSONEachRow lines awaiting insert
	flush := func() {
		if len(pending) == 0 || ctx.Err() != nil { // shutting down: final flush sends it
			return
		}
		batch := pending
		pending = nil
		insertCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
		err := ch.InsertJSONEachRow(insertCtx, cfg.CHTable, batch, 5)
		cancel()
		if err != nil {
			log.Printf("insert failed (%d rows): %v — re-queuing", len(batch), err)
			stats.flushErrors.Add(1)
			// Re-queue with a bound.
			pending = append(batch, pending...)
			if len(pending) > cfg.QueueLimit {
				excess := len(pending) - cfg.QueueLimit
				pending = pending[excess:]
				stats.dropped.Add(int64(excess))
				log.Printf("queue overflow: dropped %d oldest rows", excess)
			}
			return
		}
		stats.inserted.Add(int64(len(batch)))
	}

	ticker := time.NewTicker(cfg.FlushInterval)
	defer ticker.Stop()

	for {
		select {
		case row, ok := <-rows:
			if ok {
				b, err := json.Marshal(row)
				if err != nil {
					stats.parseErrors.Add(1)
					continue
				}
				pending = append(pending, b)
				if len(pending) >= cfg.BatchSize {
					flush()
				}
				continue
			}
			// rows closed (shutdown): final flush with a fresh context, since
			// ctx is already cancelled.
			if len(pending) > 0 {
				flushCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				err := ch.InsertJSONEachRow(flushCtx, cfg.CHTable, pending, 3)
				cancel()
				if err != nil {
					log.Printf("final flush failed (%d rows dropped): %v", len(pending), err)
				} else {
					stats.inserted.Add(int64(len(pending)))
				}
			}
			return
		case <-ticker.C:
			flush()
		}
	}
}
