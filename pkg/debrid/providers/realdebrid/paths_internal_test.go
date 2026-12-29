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
