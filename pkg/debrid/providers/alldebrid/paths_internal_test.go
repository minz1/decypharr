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
	index := 0
	commontest.AssertContained(t, len(names), (&AllDebrid{}).flattenFiles("t", nodes, "", &index))

	index = 0
	nested := []MagnetFile{{Name: "..", Elements: []MagnetFile{{Name: "../x.mkv", Size: 1}}}}
	files := (&AllDebrid{}).flattenFiles("t", nested, "", &index)
	commontest.AssertContained(t, 1, files)
}
