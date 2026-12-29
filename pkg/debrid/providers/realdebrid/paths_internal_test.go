package realdebrid

import (
	"encoding/json"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/debrid/common/commontest"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func TestTorrentFilesContainHostileNames(t *testing.T) {
	t.Parallel()
	names := []string{"../../etc/passwd", "/etc/shadow", "a/../../b.mkv", `..\evil.mkv`, `C:\c.mkv`, "..", "d\x00.mkv"}
	rows := make([]map[string]any, 0)
	links := make([]string, 0)
	for i, name := range names {
		rows = append(rows, map[string]any{"id": i, "path": name, "bytes": 1, "selected": 1})
		links = append(links, "http://example.test/l")
	}
	raw, err := json.Marshal(map[string]any{"files": rows, "links": links})
	if err != nil {
		t.Fatal(err)
	}
	var data torrentInfo
	if err = json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	provider := &RealDebrid{}
	torrent := &types.Torrent{ID: "t", Name: ".."}
	selected, err := provider.getSelectedFiles(t.Context(), torrent, data)
	if err != nil {
		t.Fatal(err)
	}
	commontest.AssertContained(t, len(names), selected)
	commontest.AssertContained(t, len(names), provider.getTorrentFiles(torrent, data))
	commontest.AssertContained(t, 1, provider.handleRarFallback(torrent, data))
}

func TestFilesSharingABaseNameAcrossFoldersAreKeptApart(t *testing.T) {
	t.Parallel()
	rows := make([]map[string]any, 0)
	links := make([]string, 0)
	for i, name := range commontest.DuplicateFileNames() {
		rows = append(rows, map[string]any{"id": i, "path": "/" + name, "bytes": 1, "selected": 1})
		links = append(links, "http://example.test/"+name)
	}
	raw, err := json.Marshal(map[string]any{"files": rows, "links": links})
	if err != nil {
		t.Fatal(err)
	}
	var data torrentInfo
	if err = json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	provider := &RealDebrid{}
	torrent := &types.Torrent{ID: "t"}
	selected, err := provider.getSelectedFiles(t.Context(), torrent, data)
	if err != nil {
		t.Fatal(err)
	}
	commontest.AssertKeptApart(t, selected)
	commontest.AssertKeptApart(t, provider.getTorrentFiles(torrent, data))
	for _, file := range selected {
		if want := "http://example.test/" + file.Path; file.Link != want {
			t.Errorf("file %q has link %q", file.Name, file.Link)
		}
	}
}

func TestMatchRarEntry(t *testing.T) {
	t.Parallel()
	files := []types.File{
		{Path: "Season 1/Ep 1.mkv"}, {Path: "Season 2/Ep 1.mkv"}, {Path: "What?.mkv"},
	}
	for entry, want := range map[string]int{
		`Season 1\Ep 1.mkv`:      0,
		"Season 2/Ep 1.mkv":      1,
		`Show\Season 2\Ep 1.mkv`: 1,
		"What_.mkv":              2,
		"Ep 1.mkv":               -1,
		"Season 3/Ep 1.mkv":      -1,
		"other.mkv":              -1,
	} {
		got, found := matchRarEntry(entry, files)
		if !found {
			got = -1
		}
		if got != want {
			t.Errorf("matchRarEntry(%q) = %d, want %d", entry, got, want)
		}
	}
}
