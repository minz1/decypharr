package parser

import (
	"errors"
	"fmt"
	"sort"

	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

// segmentLayout is an immutable prefix index over decoded article segments.
// Archive parsers construct it once and use binary search for every file range
// instead of rescanning the entire NZB segment list per extracted file.
type segmentLayout struct {
	segments []storage.NZBSegment
	ends     []int64 // exclusive absolute end for each segment
	size     int64
}

func newSegmentLayout(segments []storage.NZBSegment) (*segmentLayout, error) {
	layout := &segmentLayout{
		segments: segments,
		ends:     make([]int64, len(segments)),
	}
	for index, segment := range segments {
		if segment.MessageID == "" {
			return nil, fmt.Errorf("segment %d has no message ID", index)
		}
		if segment.Bytes <= 0 {
			return nil, fmt.Errorf("segment %s has non-positive size %d", segment.MessageID, segment.Bytes)
		}
		end := layout.size + segment.Bytes
		if end < layout.size {
			return nil, fmt.Errorf("segment layout size overflows int64 at segment %s", segment.MessageID)
		}
		layout.ends[index] = end
		layout.size = end
	}
	return layout, nil
}

// slice returns descriptors covering [offset, offset+length), with output
// offsets that start at out.
func (l *segmentLayout) slice(offset, length, out int64) ([]storage.NZBSegment, error) {
	if length <= 0 {
		return nil, nil
	}
	if offset < 0 {
		return nil, fmt.Errorf("negative offset: %d", offset)
	}
	end := offset + length
	if end < offset {
		return nil, fmt.Errorf("range overflows int64: offset=%d length=%d", offset, length)
	}
	if offset >= l.size || end > l.size {
		covered := max(int64(0), l.size-offset)
		covered = min(covered, length)
		return nil, fmt.Errorf(
			"range [%d, %d] is only partially covered (%d of %d bytes)",
			offset,
			end-1,
			covered,
			length,
		)
	}

	first := sort.Search(len(l.ends), func(index int) bool {
		return l.ends[index] > offset
	})
	last := sort.Search(len(l.ends), func(index int) bool {
		return l.ends[index] >= end
	})
	if first == len(l.ends) || last == len(l.ends) {
		return nil, fmt.Errorf("range [%d, %d] has no source segments", offset, end-1)
	}

	result := make([]storage.NZBSegment, 0, last-first+1)
	var outputPosition int64
	for index := first; index <= last; index++ {
		segment := l.segments[index]
		segmentStart := int64(0)
		if index > 0 {
			segmentStart = l.ends[index-1]
		}
		segmentEnd := l.ends[index]
		overlapStart := max(segmentStart, offset)
		overlapEnd := min(segmentEnd, end)
		bytesToRead := overlapEnd - overlapStart
		segment.SegmentDataStart += overlapStart - segmentStart
		segment.Bytes = bytesToRead
		segment.StartOffset = out + outputPosition
		segment.EndOffset = segment.StartOffset + bytesToRead - 1
		result = append(result, segment)
		outputPosition += bytesToRead
	}
	if outputPosition != length {
		return nil, fmt.Errorf(
			"range [%d, %d] has a source gap (%d of %d bytes covered)",
			offset,
			end-1,
			outputPosition,
			length,
		)
	}
	return result, nil
}

func getNZBSegments(index int, file manifest.File, group *FileGroup) (int64, []storage.NZBSegment, error) {
	if len(file.Segments) == 0 {
		return 0, nil, fmt.Errorf("file %q has no segments", file.Filename)
	}

	sort.Slice(file.Segments, func(i, j int) bool {
		return file.Segments[i].Number < file.Segments[j].Number
	})

	// Segment numbers must form one contiguous range (usually 1..N, some
	// posters number from 0). A file with holes or duplicates cannot produce
	// a consistent offset map: the old code zero-filled missing slots, which
	// leaked segments with empty message-ids and offset 0 into the .meta
	// files, the streaming reader (non-monotonic offset table breaks its
	// binary search), and Download. Reject such files outright.
	minSegNum, numbersErr := checkSegmentNumbers(file)
	if numbersErr != nil {
		return 0, nil, numbersErr
	}

	sizing := group.segmentSizing(index, file)
	segmentGroup := ""
	if len(file.Groups) > 0 {
		segmentGroup = file.Groups[0]
	}

	nzbSegments := make([]storage.NZBSegment, len(file.Segments))
	var currentOffset int64
	for idx, segment := range file.Segments {
		// A segment without a message id can never be fetched; it would also
		// defeat the empty-slot duplicate check below.
		if segment.MessageID == "" {
			return 0, nil, fmt.Errorf("file %q segment %d has no message id", file.Filename, segment.Number)
		}
		segSize := sizing.sizeOf(idx, len(file.Segments), segment.Bytes)
		if segSize <= 0 {
			return 0, nil, fmt.Errorf("file %q segment %d has non-positive size", file.Filename, segment.Number)
		}

		// Normalize to the range base so 0- and 1-indexed numbering both map
		// onto a dense array. A duplicate number means the range check above
		// passed on count alone while another slot stays empty — reject.
		segIdx := segment.Number - minSegNum
		if nzbSegments[segIdx].MessageID != "" {
			return 0, nil, fmt.Errorf("file %q has duplicate segment number %d", file.Filename, segment.Number)
		}
		nzbSegments[segIdx] = storage.NZBSegment{
			Number:      segment.Number,
			MessageID:   segment.MessageID,
			Bytes:       segSize,
			StartOffset: currentOffset,
			EndOffset:   currentOffset + segSize - 1,
			Group:       segmentGroup,
		}
		currentOffset += segSize
	}
	return currentOffset, nzbSegments, nil
}

func checkSegmentNumbers(file manifest.File) (int, error) {
	distinct := make(map[int]struct{}, len(file.Segments))
	minNum, maxNum := file.Segments[0].Number, file.Segments[0].Number
	for _, seg := range file.Segments {
		distinct[seg.Number] = struct{}{}
		minNum = min(minNum, seg.Number)
		maxNum = max(maxNum, seg.Number)
	}
	span := maxNum - minNum + 1
	repeated := len(file.Segments) - len(distinct)
	if len(distinct) == span && repeated == 0 {
		return minNum, nil
	}
	holes := &SegmentHolesError{File: file.Filename, Present: len(distinct), Span: span, Repeated: repeated}
	if len(distinct) < span && repeated == 0 && !file.Rewritten && minNum == 1 {
		return 0, holes
	}
	return 0, errors.New(holes.Error())
}

func untypedHoles(err error) error {
	if holes, ok := errors.AsType[*SegmentHolesError](err); ok {
		return errors.New(holes.Error())
	}
	return err
}

// yencDecodedRatio estimates decoded size from encoded bytes (~3% yEnc overhead).
const yencDecodedRatio = 0.97

func estimateDecodedSize(encoded int64) int64 {
	return int64(float64(encoded) * yencDecodedRatio)
}

// segmentSizing holds the decoded sizes used to lay out one posted file.
type segmentSizing struct {
	segmentSize int64
	fileSize    int64
}

// segmentSizing prefers per-file yEnc metadata over the group's; the last
// file of a group uses the group's recorded last-file size.
func (f *FileGroup) segmentSizing(index int, file manifest.File) segmentSizing {
	metadata := *f.getMetadata()
	key := fileMetaKey(file)
	partMeta := f.fileMeta[key]
	sizing := segmentSizing{segmentSize: metadata.segmentSize, fileSize: metadata.fileSize}
	if partMeta.segmentSize > 0 {
		sizing.segmentSize = partMeta.segmentSize
	}
	if partMeta.fileSize > 0 {
		sizing.fileSize = partMeta.fileSize
		return sizing
	}
	isLegacyPositionalLast := metadata.lastFileKey == "" && index == len(f.Files)-1
	isRecordedLast := metadata.lastFileKey != "" && metadata.lastFileKey == key
	if isLegacyPositionalLast || isRecordedLast {
		sizing.fileSize = metadata.lastFileSize
	}
	return sizing
}

// sizeOf returns the decoded size of segment idx of count, falling back to an
// estimate from its encoded bytes.
func (s segmentSizing) sizeOf(idx, count int, encoded int64) int64 {
	size := s.segmentSize
	if idx == count-1 {
		size = s.lastSegmentSize(count, encoded)
	}
	if size <= 0 {
		size = estimateDecodedSize(encoded)
	}
	return size
}

// lastSegmentSize: the last segment may be smaller. When the file size is
// inconsistent with the segment count by more than 1.5 segments (metadata
// from a different file, e.g. mixed groups), estimate from encoded bytes.
func (s segmentSizing) lastSegmentSize(count int, encoded int64) int64 {
	fullSegsSize := s.segmentSize * int64(count-1)
	diff := s.fileSize - (fullSegsSize + s.segmentSize)
	if diff < 0 {
		diff = -diff
	}
	if diff > s.segmentSize*3/2 {
		return estimateDecodedSize(encoded)
	}
	return s.fileSize - fullSegsSize
}
