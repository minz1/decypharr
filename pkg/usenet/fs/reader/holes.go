package reader

import (
	"github.com/sirrobot01/decypharr/internal/nntp"
)

const (
	maxHoleRun     = 4
	maxHoles       = 64
	maxHolePercent = 2
	percent        = 100
	holeEdgeBytes  = 8 << 20
)

func (sf *SegmentFetcher) fillHole(segIdx int, answer nntp.Answer, err error) bool {
	if sf.config.FailOnMissing || answer.Kind() != nntp.AnswerMissing || !sf.cache.reserveHole(segIdx) {
		return false
	}
	writer := sf.cache.StreamWriter(segIdx)
	if writer == nil {
		return false
	}
	size := sf.cache.segments[segIdx].SegmentDataStart + sf.cache.SegmentDataSize(segIdx)
	if n, writeErr := writer.Adopt(make([]byte, size)); writeErr != nil || n == 0 {
		writer.Discard()
		return false
	}
	writer.Finalize()
	sf.stats.FilledHoles.Add(1)
	sf.logger.Warn().Err(err).
		Int("segment", segIdx).
		Int64("offset", sf.cache.SegmentOffset(segIdx)).
		Msg("Article missing on all providers; serving zeros")
	return true
}

func (sc *SegmentCache) reserveHole(segIdx int) bool {
	off, size := sc.SegmentOffset(segIdx), sc.SegmentDataSize(segIdx)
	if off < holeEdgeBytes || off+size > sc.totalSize-holeEdgeBytes {
		return false
	}
	sc.holeMu.Lock()
	defer sc.holeMu.Unlock()
	if sc.holes[segIdx] {
		return true
	}
	run := 1
	for i := segIdx - 1; sc.holes[i]; i-- {
		run++
	}
	for i := segIdx + 1; sc.holes[i]; i++ {
		run++
	}
	if run > maxHoleRun || len(sc.holes) >= maxHoles || (sc.holeBytes+size)*percent > sc.totalSize*maxHolePercent {
		return false
	}
	if sc.holes == nil {
		sc.holes = make(map[int]bool)
	}
	sc.holes[segIdx] = true
	sc.holeBytes += size
	return true
}
