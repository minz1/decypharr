package premiumize

import (
	"strconv"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/debrid/common/commontest"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func keptFiles(names []string) transferTree {
	var found []types.File
	for i, name := range names {
		addFile(&found, "t", "f", name, 1, strconv.Itoa(i), "http://example.test/f")
	}
	tree := transferTree{files: map[string]types.File{}}
	(&Premiumize{}).keepFiles(&tree, found)
	return tree
}

func TestAddFileContainsHostileNames(t *testing.T) {
	t.Parallel()
	names := commontest.HostileFileNames()
	files := keptFiles(names).files
	commontest.AssertContained(t, len(names), files)
	if files["Episode 1.mkv"].Path != "Season 1/Episode 1.mkv" {
		t.Fatalf("nested path lost: %+v", files["Episode 1.mkv"])
	}
}

func TestFilesSharingABaseNameAcrossFoldersAreKeptApart(t *testing.T) {
	t.Parallel()
	tree := keptFiles(commontest.DuplicateFileNames())
	commontest.AssertKeptApart(t, tree.files)
	if len(tree.links) != len(tree.files) {
		t.Fatalf("links = %v", tree.links)
	}
}
