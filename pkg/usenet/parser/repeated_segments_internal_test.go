package parser

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/storage"
)

func repeatSegments(t *testing.T, document []byte, edit func(id string, number int) string) []byte {
	t.Helper()
	const open = `<segment bytes="`
	parts := strings.Split(string(document), open)
	for i := 1; i < len(parts); i++ {
		element, rest, ok := strings.Cut(parts[i], "</segment>")
		if !ok {
			t.Fatalf("segment %d of the document is not closed", i)
		}
		id := element[strings.LastIndexByte(element, '>')+1:]
		parts[i] = element + "</segment>" + edit(id, i) + rest
	}
	return []byte(strings.Join(parts, open))
}

func TestRepeatedSegmentNumbersParseLikeAPlainPost(t *testing.T) {
	t.Parallel()
	data := bytes.Repeat([]byte("0123456789abcdef"), articleSize*3/16)
	backend, plain := post(t, "repeats", "", []postedFile{{name: "movie.mkv", data: data}})
	repeated := repeatSegments(t, plain, func(_ string, number int) string {
		if number != 2 {
			return ""
		}
		return fmt.Sprintf(`<segment bytes="768000" number="%d">other-copy@x</segment>`, number)
	})
	if bytes.Equal(plain, repeated) {
		t.Fatal("the document has no repeated number")
	}
	want, _, err := parseAndProcess(t.Context(), backend.parser(), "release.nzb", plain)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := parseAndProcess(t.Context(), backend.parser(), "release.nzb", repeated)
	if err != nil {
		t.Fatalf("repeated numbers were refused: %v", err)
	}
	if len(got.Files) != 1 || got.Files[0].Size != int64(len(data)) {
		t.Fatalf("files = %+v, want one of %d bytes", got.Files, len(data))
	}
	if g, w := backend.contentHash(t, got.Files[0]), backend.contentHash(t, want.Files[0]); g != w {
		t.Fatalf("content = %s, want %s", g, w)
	}
}

func TestRepeatedSegmentNumbersBesideAGapNameTheGap(t *testing.T) {
	t.Parallel()
	data := bytes.Repeat([]byte("0123456789abcdef"), articleSize*3/16)
	backend, plain := post(t, "gap", "", []postedFile{{name: "movie.mkv", data: data}})
	gap := []byte(strings.Replace(string(plain), `number="2"`, `number="1"`, 1))
	_, outcome, err := parseAndProcess(t.Context(), backend.parser(), "release.nzb", gap)
	if err == nil || !strings.Contains(err.Error(), "2 of 3 numbers present, 0 repeated") {
		t.Fatalf("error = %v, want the gap at segment 2", err)
	}
	if outcome.Verdict != VerdictSegmentsMissing {
		t.Fatalf("verdict = %v, want segments missing", outcome.Verdict)
	}
}

func TestEscapedMessageIDIsFetchedDecoded(t *testing.T) {
	t.Parallel()
	data := bytes.Repeat([]byte("0123456789abcdef"), articleSize/16)
	backend, plain := post(t, "escaped", "", []postedFile{{name: "movie.mkv", data: data}})
	id := articleID("escaped", "movie.mkv", 0)
	const decoded = "a&b$c@x"
	backend.articles[decoded] = backend.articles[id]
	delete(backend.articles, id)
	document := bytes.Replace(plain, []byte(id), []byte("a&amp;b&#36;c@x"), 1)
	nzb, _, err := parseAndProcess(t.Context(), backend.parser(), "release.nzb", document)
	if err != nil {
		t.Fatal(err)
	}
	want := []storage.NZBSegment{nzb.Files[0].Segments[0]}
	want[0].MessageID = decoded
	if got := nzb.Files[0].Segments; len(got) != 1 || got[0] != want[0] {
		t.Fatalf("segments = %+v, want the decoded ID %q", got, decoded)
	}
}
