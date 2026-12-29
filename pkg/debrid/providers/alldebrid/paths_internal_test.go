package alldebrid

import (
	"testing"

	"github.com/sirrobot01/decypharr/pkg/debrid/common/commontest"
)

func TestFlattenFilesContainsHostileNames(t *testing.T) {
	t.Parallel()
	names := commontest.HostileFileNames()
	nodes := make([]MagnetFile, 0, len(names))
	for _, name := range names {
		nodes = append(nodes, MagnetFile{Name: name, Size: 1})
	}
	commontest.AssertContained(t, len(names), (&AllDebrid{}).flattenFiles("t", nodes))

	nested := []MagnetFile{{Name: "..", Elements: []MagnetFile{{Name: "../x.mkv", Size: 1}}}}
	files := (&AllDebrid{}).flattenFiles("t", nested)
	commontest.AssertContained(t, 1, files)
}

func TestFilesSharingABaseNameAcrossFoldersAreKeptApart(t *testing.T) {
	t.Parallel()
	season := func(name string) MagnetFile {
		return MagnetFile{Name: name, Elements: []MagnetFile{
			{Name: "Ep 1.mkv", Size: 1, Link: name + "/Ep 1.mkv"},
			{Name: "Ep 2.mkv", Size: 1, Link: name + "/Ep 2.mkv"},
		}}
	}
	files := (&AllDebrid{}).flattenFiles("t", []MagnetFile{season("Season 1"), season("Season 2")})
	commontest.AssertKeptApart(t, files)
	ids := map[string]bool{}
	for _, file := range files {
		ids[file.ID] = true
		if file.Link != file.Path {
			t.Errorf("file %q has link %q", file.Name, file.Link)
		}
	}
	if len(ids) != len(files) {
		t.Errorf("ids = %v", ids)
	}
}
