package torbox

import (
	"encoding/json"
	"slices"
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
	(&Torbox{}).fillFiles(torrent, &data)
	commontest.AssertContained(t, len(rows), torrent.Files)
	if torrent.OriginalFilename != "etc" {
		t.Fatalf("original filename = %q", torrent.OriginalFilename)
	}
}

func TestFilesSharingABaseNameAcrossFoldersAreKeptApart(t *testing.T) {
	t.Parallel()
	data := torboxInfo{Name: "show", DownloadFinished: true}
	for i, name := range commontest.DuplicateFileNames() {
		raw, err := json.Marshal(map[string]any{"id": i, "name": name, "size": 1})
		if err != nil {
			t.Fatal(err)
		}
		data.Files = slices.Grow(data.Files, 1)[:len(data.Files)+1]
		if err = json.Unmarshal(raw, &data.Files[i]); err != nil {
			t.Fatal(err)
		}
	}
	torrent := &types.Torrent{ID: "t"}
	(&Torbox{}).fillFiles(torrent, &data)
	commontest.AssertKeptApart(t, torrent.Files)
	for _, file := range torrent.Files {
		if file.Link != "torbox://t/"+file.ID {
			t.Errorf("file %q has link %q", file.Name, file.Link)
		}
	}
}
