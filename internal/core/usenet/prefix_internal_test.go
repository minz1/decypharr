package usenet

import (
	"encoding/binary"
	"testing"
)

const rarMethod3 = 3 << 7

// compressedPrefix is a RAR5 volume whose only entry is a compressed movie that
// continues into the next volume.
func compressedPrefix(name string, data []byte, unpacked int) []byte {
	const splitAfter = 0x10
	out := append([]byte("Rar!\x1a\x07\x01\x00"), rarBlock([]byte{1, 0, 0})...)
	file := binary.AppendUvarint([]byte{2, 2 | splitAfter}, uint64(len(data)))
	file = binary.AppendUvarint(append(file, 0), uint64(unpacked))
	file = binary.AppendUvarint(append(file, 0x20), rarMethod3)
	file = binary.AppendUvarint(append(file, 1), uint64(len(name)))
	return append(append(out, rarBlock(append(file, name...))...), data...)
}

func TestACompressedPrefixDoesNotProveALaterVolumeLacksAStoredMovie(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Release.part01.rar", compressedPrefix("Movie.mkv", video(testPart), 4*testPart))
	later := s.post("Release.part02.rar", blob("", testPart))
	s.source.drop(later.ids...)
	got := s.run("Release.nzb")
	refused(t, got, compressedRelease)
	if got.Retryable {
		t.Fatalf("result = %+v, want no verdict without a retry", got.PipelineResult)
	}
}
