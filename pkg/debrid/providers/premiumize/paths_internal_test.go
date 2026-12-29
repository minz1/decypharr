package premiumize

import (
	"strconv"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/debrid/common/commontest"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func TestAddFileContainsHostileNames(t *testing.T) {
	t.Parallel()
	files := map[string]types.File{}
	var links []string
	names := commontest.HostileFileNames()
	for i, name := range names {
		(&Premiumize{}).addFile(files, &links, "t", name, name, 1, strconv.Itoa(i), "http://example.test/f")
	}
	commontest.AssertContained(t, len(names), files)
	if files["Episode 1.mkv"].Path != "Season 1/Episode 1.mkv" {
		t.Fatalf("nested path lost: %+v", files["Episode 1.mkv"])
	}
}
