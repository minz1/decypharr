package usenet

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

func TestSavedMessageIDsFetchRawOrDecoded(t *testing.T) {
	t.Parallel()
	u, srv := gateHarness(t, nil)
	payload := append([]byte("\x1a\x45\xdf\xa3"), make([]byte, 2000)...)
	srv.AddArticle("<a&b@gate>", nntpd.Encode(payload, "Movie.mkv", 1, int64(len(payload)), 0))
	for name, id := range map[string]string{"raw": "a&amp;b@gate", "decoded": "a&b@gate"} {
		if _, _, answer, err := u.nntp.Stat(t.Context(), nntp.WorkloadDownload, id); err != nil {
			t.Fatalf("%s ID: STAT answered %v: %v", name, answer, err)
		}
		file := gateFile(len(payload))
		file.Segments = []storage.NZBSegment{{
			Number: 1, MessageID: id, Bytes: int64(len(payload)), EndOffset: int64(len(payload)) - 1,
		}}
		if err := u.VerifyFileHead(t.Context(), &file); err != nil {
			t.Fatalf("%s ID: head read failed: %v", name, err)
		}
	}
}
