package usenet

import (
	"encoding/binary"
	"os"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

func savedNZB(id string) *storage.NZB {
	return &storage.NZB{ID: "saved", Files: []storage.NZBFile{
		{Name: "first.mkv", Segments: []storage.NZBSegment{{Number: 1, MessageID: "x&amp;y@gate", Bytes: 1}}},
		{Name: "Movie.mkv", Segments: []storage.NZBSegment{{Number: 1, MessageID: id, Bytes: 1}}},
	}}
}

func blobBeforeLiteralIDs(codec *nzbCodec, nzb *storage.NZB) []byte {
	header := encodeHeader(nzb)
	segments, ids := encodeSegments(nzb)
	blob := []byte{codecMagicV2}
	for _, region := range [][]byte{header[:len(header)-1], segments} {
		packed := codec.enc.EncodeAll(region, nil)
		blob = append(binary.AppendUvarint(blob, uint64(len(packed))), packed...)
	}
	return append(blob, codec.enc.EncodeAll(ids, nil)...)
}

func protoBlob(t *testing.T, nzb *storage.NZB) []byte {
	t.Helper()
	saved := &NZBProto{Id: nzb.ID}
	for _, file := range nzb.Files {
		saved.Files = append(saved.Files, &NZBFileProto{Name: file.Name, Segments: []*NZBSegmentProto{
			{Number: 1, MessageId: file.Segments[0].MessageID, Bytes: 1},
		}})
	}
	blob, err := proto.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

func savedIDs(t *testing.T, store *NZBStorage) []string {
	t.Helper()
	whole, err := store.GetNZB("saved")
	if err != nil {
		t.Fatal(err)
	}
	file, err := store.GetNZBFile("saved", "Movie.mkv")
	if err != nil {
		t.Fatal(err)
	}
	sampled, err := store.SampleFileMessageIDs("saved", "Movie.mkv", 100)
	if err != nil {
		t.Fatal(err)
	}
	return append(sampled, whole.Files[1].Segments[0].MessageID, file.Segments[0].MessageID)
}

func checkSavedID(t *testing.T, blob []byte, id string) {
	t.Helper()
	u, srv := gateHarness(t, nil)
	srv.AddArticle("<"+id+">", nntpd.Encode([]byte("payload"), "Movie.mkv", 1, 7, 0))
	path, err := u.nzbStorage.metaFilePath("saved")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+".new", blob, metaFileMode); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	want := []string{id, id, id}
	if got := savedIDs(t, u.nzbStorage); !slices.Equal(got, want) {
		t.Fatalf("message ids = %q, want %q", got, want)
	}
	whole, err := u.nzbStorage.GetNZB("saved")
	if err != nil {
		t.Fatal(err)
	}
	if err = u.nzbStorage.AddNZB(whole); err != nil {
		t.Fatal(err)
	}
	if got := savedIDs(t, u.nzbStorage); !slices.Equal(got, want) {
		t.Fatalf("message ids after a rewrite = %q, want %q", got, want)
	}
	if _, _, answer, statErr := u.nntp.Stat(t.Context(), nntp.WorkloadDownload, id); statErr != nil {
		t.Fatalf("STAT answered %v: %v", answer, statErr)
	}
}

func TestSavedMessageIDsAreReadOnceFromEveryFormat(t *testing.T) {
	t.Parallel()
	codec := testCodec(t)
	for name, row := range map[string]struct {
		blob []byte
		want string
	}{
		"now, an ampersand":           {codec.encodeNZBV2(savedNZB("a&b@gate")), "a&b@gate"},
		"now, entity text":            {codec.encodeNZBV2(savedNZB("a&amp;b@gate")), "a&amp;b@gate"},
		"before, escaped":             {blobBeforeLiteralIDs(codec, savedNZB("a&amp;b@gate")), "a&b@gate"},
		"before, escaped entity text": {blobBeforeLiteralIDs(codec, savedNZB("a&amp;amp;b@gate")), "a&amp;b@gate"},
		"protobuf, escaped":           {protoBlob(t, savedNZB("a&amp;b@gate")), "a&b@gate"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checkSavedID(t, row.blob, row.want)
		})
	}
}

func TestPostedMessageIDIsDecodedOnce(t *testing.T) {
	t.Parallel()
	for posted, want := range map[string]string{"a&amp;amp;b@x": "<a&amp;b@x>", "a&amp;b@x": "<a&b@x>"} {
		decoded, err := manifest.Decode(strings.NewReader(
			`<nzb><file subject="f"><segments><segment number="1">` + posted + `</segment></segments></file></nzb>`))
		if err != nil {
			t.Fatal(err)
		}
		if got := nntp.FormatMessageID(decoded.Files[0].Segments[0].MessageID); got != want {
			t.Errorf("%s in an NZB asks for %s, want %s", posted, got, want)
		}
	}
}
