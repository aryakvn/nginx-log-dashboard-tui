package main

import (
	"math"
	"strings"
)

const (
	historyWindow = 20
	minActive     = 6 // buckets with requests needed for an estimate
)

type trafficAnalysis struct {
	active    int
	requests  float64
	errors    float64
	checked   int
	anomalies []errorAnomaly
}

type errorAnomaly struct {
	bucket
	baseline float64 // fraction of requests with status >= 400
}

// analyzeTraffic uses the server clock. The range can cut through its first
// bucket, and fillBuckets can include timestamps ahead of the current bucket.
func analyzeTraffic(timeline []bucket, nowBucket string) trafficAnalysis {
	var result trafficAnalysis
	if len(timeline) < 2 {
		return result
	}
	now, _, _ := strings.Cut(nowBucket, ".")
	complete := timeline[1:]
	for i, b := range complete {
		if b.Time >= now {
			complete = complete[:i]
			break
		}
		if b.Requests == 0 {
			continue
		}
		// Score each observation against only the preceding history.
		history := complete[max(0, i-historyWindow):i]
		if activeBuckets(history) < minActive {
			continue
		}
		result.checked++
		if baseline, unusual := unusualErrorRate(history, b); unusual {
			result.anomalies = append(result.anomalies, errorAnomaly{b, baseline})
		}
	}

	recent := complete[max(0, len(complete)-historyWindow):]
	result.active = activeBuckets(recent)
	if result.active < minActive {
		return result
	}
	// Exponentially weighted means for one interval. Ignore leading empty
	// buckets before traffic starts, but keep subsequent gaps as zero volume.
	const decay = 0.8
	var weight float64
	for _, b := range recent {
		if weight == 0 && b.Requests == 0 {
			continue
		}
		weight = decay*weight + 1
		result.requests = decay*result.requests + float64(b.Requests)
		result.errors = decay*result.errors + float64(b.Errors)
	}
	result.requests /= weight
	result.errors /= weight
	return result
}

func activeBuckets(history []bucket) int {
	active := 0
	for _, b := range history {
		if b.Requests > 0 {
			active++
		}
	}
	return active
}

// unusualErrorRate compares proportions so a change in traffic alone does
// not raise an alert. The caller supplies active history and a nonempty bucket.
func unusualErrorRate(history []bucket, current bucket) (float64, bool) {
	var requests, errors float64
	for _, b := range history {
		requests += float64(b.Requests)
		errors += float64(b.Errors)
	}
	rate := errors / requests
	var variance float64
	for _, b := range history {
		if b.Requests > 0 {
			diff := float64(b.Errors)/float64(b.Requests) - rate
			variance += float64(b.Requests) * diff * diff
		}
	}
	variance /= requests

	// Allow for sampling noise in both rates, even after an error-free
	// baseline. Require a difference of at least three errors as well.
	n := float64(current.Requests)
	p := (errors + 1) / (requests + 2)
	noise := p * (1 - p) * (1/n + 1/requests)
	limit := 3 * math.Sqrt(max(variance, noise))
	return rate, math.Abs(float64(current.Errors)-n*rate) >= max(3, n*limit)
}
