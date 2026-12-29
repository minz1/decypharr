package usenet

import (
	"math"
	"slices"

	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

type partSize struct {
	segment int64
	file    int64
}

func partSizeOf(head nntp.YencMetadata) partSize {
	segment := head.PartSize
	if segment <= 0 && head.Begin > 0 && head.End >= head.Begin {
		segment = head.End - head.Begin + 1
	}
	return partSize{segment: segment, file: head.Size}
}

func (p partSize) sizes(count int) (int64, int64, bool) {
	if count == 1 {
		size := p.file
		if size <= 0 {
			size = p.segment
		}
		return size, size, size > 0
	}
	if p.segment <= 0 || p.file <= 0 || p.segment > p.file/int64(count-1) {
		return 0, 0, false
	}
	last := p.file - p.segment*int64(count-1)
	return p.segment, last, last > 0 && last/2 <= p.segment+p.segment/4
}

func fileSegments(file *postedFile, part partSize) ([]meta.Segment, bool) {
	count := len(file.segments)
	full, last, ok := part.sizes(count)
	if !ok {
		return nil, false
	}
	group := ""
	if len(file.groups) > 0 {
		group = file.groups[0]
	}
	out := make([]meta.Segment, count)
	var offset int64
	for i, segment := range file.segments {
		size := full
		if i == count-1 {
			size = last
		}
		out[i] = meta.Segment{
			Number:      segment.Number,
			MessageID:   segment.MessageID,
			Bytes:       size,
			StartOffset: offset,
			EndOffset:   offset + size - 1,
			Group:       group,
		}
		offset += size
	}
	return out, true
}

type layout struct {
	segments []meta.Segment
	ends     []int64
}

func (l *layout) add(segments []meta.Segment) bool {
	for _, segment := range segments {
		size := l.size()
		if segment.Bytes <= 0 || size > math.MaxInt64-segment.Bytes {
			return false
		}
		l.segments = append(l.segments, segment)
		l.ends = append(l.ends, size+segment.Bytes)
	}
	return true
}

func (l *layout) size() int64 {
	if len(l.ends) == 0 {
		return 0
	}
	return l.ends[len(l.ends)-1]
}

func (l *layout) at(offset int64) int {
	index, found := slices.BinarySearch(l.ends, offset)
	if found {
		index++
	}
	return index
}

func (l *layout) slice(ranges []archive.Range) ([]meta.Segment, int64, bool) {
	var out []meta.Segment
	var written int64
	for _, run := range ranges {
		if run.Length <= 0 || run.Offset < 0 || run.Offset > l.size()-run.Length {
			return nil, 0, false
		}
		end := run.Offset + run.Length
		for index := l.at(run.Offset); index < len(l.segments); index++ {
			segment := l.segments[index]
			start := l.ends[index] - segment.Bytes
			if start >= end {
				break
			}
			from, to := max(start, run.Offset), min(l.ends[index], end)
			segment.SegmentDataStart += from - start
			segment.Bytes = to - from
			segment.StartOffset = written
			segment.EndOffset = written + segment.Bytes - 1
			written += segment.Bytes
			out = append(out, segment)
		}
	}
	return out, written, len(out) > 0
}

func compose(spans, ranges []archive.Range) ([]archive.Range, bool) {
	var out []archive.Range
	for _, run := range ranges {
		if run.Offset < 0 || run.Length < 0 {
			return nil, false
		}
		skip, left := run.Offset, run.Length
		for _, span := range spans {
			if left == 0 {
				break
			}
			if skip >= span.Length {
				skip -= span.Length
				continue
			}
			take := min(span.Length-skip, left)
			out = append(out, archive.Range{Offset: span.Offset + skip, Length: take})
			skip, left = 0, left-take
		}
		if left > 0 {
			return nil, false
		}
	}
	return out, true
}

func total(ranges []archive.Range) int64 {
	var sum int64
	for _, run := range ranges {
		sum += run.Length
	}
	return sum
}
