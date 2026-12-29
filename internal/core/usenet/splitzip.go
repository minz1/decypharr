package usenet

import (
	"encoding/binary"
	"io"
	"math"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	zipStartLength  = 4
	zipEndLength    = 22
	zipEndDiskAt    = 4
	zipEndDirAt     = 6
	zipEndCommentAt = 20

	zipEndSignature = "PK\x05\x06"
)

func splitZIPProblem(reader io.ReaderAt, set volumeSet, spanned bool) (string, error) {
	start := make([]byte, zipStartLength)
	if err := archive.ReadFull(reader, start, 0); err != nil {
		return "", err
	}
	if string(start) != "PK\x07\x08" && string(start) != "PK\x03\x04" {
		return "the first volume is not the start of the ZIP", nil
	}
	size := set.layout.size()
	tail := make([]byte, min(set.volumes[len(set.volumes)-1].Size, zipEndLength+math.MaxUint16))
	if err := archive.ReadFull(reader, tail, size-int64(len(tail))); err != nil {
		return "", err
	}
	want := 0
	if spanned {
		want = len(set.volumes) - 1
	}
	hasEnd, valid := verifySplitZIPTail(tail, want)
	switch {
	case !hasEnd:
		return "the last volume holds no end of central directory", nil
	case !valid:
		return "the ZIP volumes do not match its end of central directory", nil
	}
	return "", nil
}

func verifySplitZIPTail(tail []byte, wantDisk int) (bool, bool) {
	foundAny := false
	for at := len(tail) - zipEndLength; at >= 0; at-- {
		if string(tail[at:at+len(zipEndSignature)]) != zipEndSignature {
			continue
		}
		foundAny = true
		if at+zipEndLength+int(binary.LittleEndian.Uint16(tail[at+zipEndCommentAt:])) != len(tail) {
			continue
		}
		disk := binary.LittleEndian.Uint16(tail[at+zipEndDiskAt:])
		directory := binary.LittleEndian.Uint16(tail[at+zipEndDirAt:])
		if disk == math.MaxUint16 || (int(disk) == wantDisk && (directory <= disk || directory == math.MaxUint16)) {
			return true, true
		}
	}
	return foundAny, false
}
