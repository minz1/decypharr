package parser

import (
	"errors"
	"html"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/storage"
)

type unlockCase struct {
	name    string
	nzbName string
	head    string
	files   []postedFile
	want    string
	data    []byte
	key     string
}

func passwordHead(passwords ...string) string {
	var head strings.Builder
	head.WriteString("<head>")
	for _, password := range passwords {
		head.WriteString(`<meta type="password">` + html.EscapeString(password) + `</meta>`)
	}
	return head.String() + "</head>"
}

func (c unlockCase) run(t *testing.T) (*memBackend, *storage.NZB, Outcome, error) {
	t.Helper()
	backend, document := post(t, c.name, "", c.files)
	document = []byte(strings.Replace(string(document), "<file ", c.head+"<file ", 1))
	name := c.nzbName
	if name == "" {
		name = "release.nzb"
	}
	nzb, outcome, err := parseAndProcess(t.Context(), backend.parser(), name, document)
	return backend, nzb, outcome, err
}

func (c unlockCase) check(t *testing.T) {
	t.Helper()
	backend, nzb, outcome, err := c.run(t)
	if err != nil {
		t.Fatalf("error = %v, outcome = %+v, want %s listed", err, outcome, c.want)
	}
	if len(nzb.Files) != 1 || nzb.Files[0].InternalPath != c.want {
		t.Fatalf("files = %+v, want only %s", nzb.Files, c.want)
	}
	got := nzb.Files[0]
	if got.IsEncrypted != (c.key != "") || c.key != "" && got.Password != c.key {
		t.Fatalf("encrypted = %v with password %q, want %q", got.IsEncrypted, got.Password, c.key)
	}
	plain := &memBackend{articles: map[string]article{"plain": {body: c.data}}}
	want := plain.contentHash(t, storage.NZBFile{Size: int64(len(c.data)), Segments: []storage.NZBSegment{
		{MessageID: "plain", Bytes: int64(len(c.data))},
	}})
	if backend.contentHash(t, got) != want {
		t.Fatal("the listed file does not read back as the movie")
	}
}

func TestArchivesOpenWithTheRightPassword(t *testing.T) {
	t.Parallel()
	small, large := movieData(20_000), movieData(maxSummedFile+20_000)
	sealed := func(data []byte, summed bool) []postedFile {
		return []postedFile{{name: "movie.7z", data: sealedDataSevenZip(t, "movie.mkv", "right", data, summed)}}
	}
	mixed := craftedRAR{members: []craftedMember{
		{name: "movie.mkv", data: small}, {name: "notes.txt", data: []byte("notes"), password: "right"},
	}}
	inner := craftedRAR{headers: "B", members: []craftedMember{{name: "movie.mkv", data: small}}}
	outer := craftedRAR{headers: "A", members: []craftedMember{{name: "inner.rar", data: inner.bytes(t)}}}
	rar := func(c craftedRAR) []postedFile { return []postedFile{{name: "movie.rar", data: c.bytes(t)}} }
	for _, row := range []unlockCase{
		{
			name: "7z data by checksum", nzbName: "release{{wrong}}.nzb", head: passwordHead("right"),
			files: sealed(small, true), data: small, key: "right",
		},
		{
			name: "7z data, wrong metadata first", nzbName: "release{{right}}.nzb", head: passwordHead("no", "never"),
			files: sealed(small, true), data: small, key: "right",
		},
		{
			name: "7z data by signature", nzbName: "release{{right}}.nzb", head: passwordHead("wrong"),
			files: sealed(small, false), data: small, key: "right",
		},
		{
			name: "large 7z data", head: passwordHead("wrong", "right"),
			files: sealed(large, true), data: large, key: "right",
		},
		{name: "clear RAR member, wrong password", head: passwordHead("wrong"), files: rar(mixed), data: small},
		{name: "clear RAR member, wrong passwords", head: passwordHead("wrong", "no"), files: rar(mixed), data: small},
		{name: "clear RAR member, no password", files: rar(mixed), data: small},
		{name: "nested RARs", head: passwordHead("A", "B"), files: rar(outer), data: small},
		{name: "nested RARs, inner password first", head: passwordHead("B", "A"), files: rar(outer), data: small},
		{
			name: "a password with spaces around it", head: `<head><meta type="password">&#32;secret&#32;</meta></head>`,
			files: rar(craftedRAR{headers: " secret ", members: []craftedMember{{name: "movie.mkv", data: small}}}),
			data:  small,
		},
		{
			name: "a padded filename password falls back to trimmed", nzbName: "release{{ secret }}.nzb",
			files: rar(craftedRAR{headers: "secret", members: []craftedMember{{name: "movie.mkv", data: small}}}),
			data:  small,
		},
	} {
		row.want = "movie.mkv"
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			row.check(t)
		})
	}
}

func TestWrongPasswordForEveryWantedMemberIsEncrypted(t *testing.T) {
	t.Parallel()
	locked := craftedRAR{members: []craftedMember{
		{name: "movie.mkv", data: movieData(500), password: "right"}, {name: "notes.txt", data: []byte("notes")},
	}}
	inner := craftedRAR{headers: "B", members: []craftedMember{{name: "movie.mkv", data: movieData(500)}}}
	for name, c := range map[string]craftedRAR{
		"member": locked, "nested": {members: []craftedMember{{name: "inner.rar", data: inner.bytes(t)}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, _, outcome, err := unlockCase{
				name:  name,
				head:  passwordHead("wrong", "no"),
				files: []postedFile{{name: "movie.rar", data: c.bytes(t)}},
			}.run(t)
			if err == nil || outcome.Verdict != VerdictArchiveEncrypted {
				t.Fatalf("outcome = %+v, error = %v, want an encrypted archive", outcome, err)
			}
		})
	}
}

func TestAPasswordCheckThatCannotReadFailsRaw(t *testing.T) {
	t.Parallel()
	reset := errors.New("connection reset by peer")
	files := []postedFile{{
		name: "movie.7z", data: sealedDataSevenZip(t, "movie.mkv", "right", movieData(10*articleSize), true),
	}}
	backend, document := post(t, "probe", "wrong", files)
	middle := articleID("probe", "movie.7z", 4)
	backend.failing = func(id string) error {
		if id == middle {
			return reset
		}
		return nil
	}
	_, outcome, err := parseAndProcess(t.Context(), backend.parser(), "release{{right}}.nzb", document)
	if !errors.Is(err, reset) || outcome.Verdict != VerdictNone {
		t.Fatalf("outcome = %+v, error = %v, want the raw read error", outcome, err)
	}
}
