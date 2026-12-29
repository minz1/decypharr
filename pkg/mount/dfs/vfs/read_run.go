package vfs

import (
	"sync/atomic"
	"time"

	"github.com/sirrobot01/decypharr/pkg/mount/dfs/vfs/ranges"
)

type readRun struct {
	lastPoke atomic.Int64

	start   int64
	end     int64
	rate    int64
	rateOff int64
	rateAt  time.Time
}

func newReadRun() *readRun {
	run := &readRun{}
	run.lastPoke.Store(-1)
	return run
}

func (run *readRun) trackLocked(r ranges.Range) {
	now := time.Now()
	if r.Pos < run.end-downloaderWindow || r.Pos > run.end+downloaderWindow {
		run.start, run.end = r.Pos, r.End()
		run.rateOff, run.rateAt = run.end, now
	}
	if run.rateAt.IsZero() {
		run.rateOff, run.rateAt = run.end, now
	}
	run.end = max(run.end, r.End())
	elapsed := now.Sub(run.rateAt)
	if elapsed < readRatePeriod {
		return
	}
	rate := int64(float64(run.end-run.rateOff) / elapsed.Seconds())
	if run.rate > 0 {
		rate = (rateHistoryWeight*run.rate + rate) / rateSmoothingTotal
	}
	run.rate, run.rateOff, run.rateAt = rate, run.end, now
}

func (run *readRun) windowLocked() int64 {
	window := max(readAheadRampFactor*(run.end-run.start), minReadAhead)
	if run.rate > 0 {
		window = min(window, max(run.rate*int64(readAheadTime/time.Second), minReadAhead))
	}
	return window
}
