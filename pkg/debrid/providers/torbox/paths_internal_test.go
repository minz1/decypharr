package torbox

import (
	"encoding/json"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/debrid/common/commontest"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func TestFillFilesContainsHostileNames(t *testing.T) {
	t.Parallel()
	rows := make([]map[string]any, 0)
	for i, name := range commontest.HostileFileNames() {
		rows = append(rows, map[string]any{"id": i, "name": name, "size": 1})
	}
	raw, err := json.Marshal(map[string]any{"name": "..", "files": rows})
	if err != nil {
		t.Fatal(err)
	}
	var data torboxInfo
	if err = json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	torrent := &types.Torrent{ID: "t"}
	(&Torbox{}).fillFiles(torrent, &data, false)
	commontest.AssertContained(t, len(rows), torrent.Files)
	if torrent.OriginalFilename != "etc" {
		t.Fatalf("original filename = %q", torrent.OriginalFilename)
	}
}
