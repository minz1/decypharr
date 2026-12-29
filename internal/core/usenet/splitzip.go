package usenet

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	zipStartLength = 4
	zipEndLength   = 22
	zipEndDiskAt   = 4
	zipEndDirAt    = 6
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
	at := bytes.LastIndex(tail, []byte("PK\x05\x06"))
	if at < 0 || len(tail)-at < zipEndLength {
		return "the last volume holds no end of central directory", nil
	}
	disk := binary.LittleEndian.Uint16(tail[at+zipEndDiskAt:])
	directory := binary.LittleEndian.Uint16(tail[at+zipEndDirAt:])
	want := 0
	if spanned {
		want = len(set.volumes) - 1
	}
	if disk != math.MaxUint16 && (int(disk) != want || directory > disk && directory != math.MaxUint16) {
		return "the ZIP volumes do not match its end of central directory", nil
	}
	return "", nil
}
