package sevenzip

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"slices"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive/archivetest"
)

func wide(v uint64) []byte {
	return binary.LittleEndian.AppendUint64([]byte{0xff}, v)
}

func TestHostileCountsAllocateNothing(t *testing.T) {
	t.Parallel()
	const declared = 60_000_000
	room := make([]byte, maxHeaderSize-64)
	streamsHead := []byte{idHeader, idMainStreamsInfo}
	unpackHead := slices.Concat(streamsHead, []byte{idUnpackInfo, idFolder})
	oneFolder := slices.Concat(unpackHead, []byte{1, 0, 1, 1, methodCopy, idCodersUnpackSize, 1, idEnd})
	for name, head := range map[string][]byte{
		"packed streams":                        slices.Concat(streamsHead, []byte{idPackInfo, 0}, wide(declared)),
		"folders":                               slices.Concat(unpackHead, wide(declared/3)),
		"more folders than the header can hold": slices.Concat(unpackHead, wide(declared)),
		"coders":                                slices.Concat(unpackHead, []byte{1, 0}, wide(declared)),
		"coder streams":                         slices.Concat(unpackHead, []byte{1, 0, 1, coderManyStreams}, wide(declared), wide(declared)),
		"files in a folder":                     slices.Concat(oneFolder, []byte{idSubStreamsInfo, idNumUnpackStream}, wide(declared)),
		"files":                                 slices.Concat([]byte{idHeader, idFilesInfo}, wide(declared)),
		"past 64 bits":                          slices.Concat([]byte{idHeader, idFilesInfo}, wide(1<<63+1)),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, files, ok, _ := parseHeader(slices.Concat(head, room))
			if ok || len(files) != 0 || len(s.packSizes) != 0 || len(s.subSizes) > 1 || len(s.folders) > 1 {
				t.Fatalf("ok = %v with %d files, %d packs, %d folders and %d sizes, want a refused header",
					ok, len(files), len(s.packSizes), len(s.folders), len(s.subSizes))
			}
			set := archivetest.Single("a.7z", sealed(nil, slices.Concat(head, room[:1<<10])))
			if _, err := List(set.Reader(), set.Vols, ""); archive.FaultOf(err) != archive.FaultFormat {
				t.Fatalf("err = %v, want a format fault", err)
			}
		})
	}
}

func TestItemBudgetSpansAWholeHeader(t *testing.T) {
	t.Parallel()
	coders := append([]byte{maxFolderStreams}, bytes.Repeat([]byte{1, methodCopy}, maxFolderStreams)...)
	b := buffer{b: bytes.Repeat(coders, 2*maxItems/maxFolderStreams)}
	read := 0
	for ; !b.bad; read++ {
		if n := b.count(minCoderSize); n > 0 {
			b.take(uint64(2 * n))
		}
	}
	if want := maxItems/maxFolderStreams + 1; read != want {
		t.Fatalf("refused after %d folders, want %d", read, want)
	}
	if !b.capped {
		t.Fatal("capped = false after exhausting item budget")
	}
	l := &lister{sealed: true}
	if err := l.headerFailure(b.capped); archive.FaultOf(err) != archive.FaultFormat {
		t.Fatalf("sealed item-budget err = %v, want FaultFormat", err)
	}
}

func TestEntriesCarryTheirChecksum(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"7z-single", "7z-solid"} {
		set := load(t, dir)
		entries, err := List(set.Reader(), set.Vols, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			data := set.Data[e.Ranges[0].Offset:][:e.Size]
			if e.CRC == nil || *e.CRC != crc32.ChecksumIEEE(data) {
				t.Errorf("%s %s: checksum = %v, want the one of its data", dir, e.Path, e.CRC)
			}
		}
	}
}
