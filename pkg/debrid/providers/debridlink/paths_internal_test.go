package debridlink

import (
	"encoding/json"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/debrid/common/commontest"
)

func TestTorrentFilesContainsHostileNames(t *testing.T) {
	t.Parallel()
	rows := make([]map[string]any, 0)
	for i, name := range commontest.HostileFileNames() {
		rows = append(rows, map[string]any{"id": string(rune('a' + i)), "name": name, "size": 1})
	}
	raw, err := json.Marshal(map[string]any{"files": rows})
	if err != nil {
		t.Fatal(err)
	}
	var data _torrentInfo
	if err = json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	files := newCtxProvider(t, "http://127.0.0.1").torrentFiles("t", &data)
	commontest.AssertContained(t, len(rows), files)
	if files["Episode 1.mkv"].Path != "Season 1/Episode 1.mkv" {
		t.Fatalf("nested path lost: %+v", files["Episode 1.mkv"])
	}
}

func TestFilesSharingABaseNameAcrossFoldersAreKeptApart(t *testing.T) {
	t.Parallel()
	rows := make([]map[string]any, 0)
	for i, name := range commontest.DuplicateFileNames() {
		rows = append(rows, map[string]any{
			"id": string(rune('a' + i)), "name": name, "size": 1, "downloadUrl": "http://example.test/" + name,
		})
	}
	raw, err := json.Marshal(map[string]any{"files": rows})
	if err != nil {
		t.Fatal(err)
	}
	var data _torrentInfo
	if err = json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	files := newCtxProvider(t, "http://127.0.0.1").torrentFiles("t", &data)
	commontest.AssertKeptApart(t, files)
	for _, file := range files {
		if want := "http://example.test/" + file.Path; file.Link != want || file.DownloadLink.Filename != file.Name {
			t.Errorf("file %q has link %q for %q", file.Name, file.Link, file.DownloadLink.Filename)
		}
	}
}
