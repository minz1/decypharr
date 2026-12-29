package parser

import (
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

func TestUnevenPartsAreNeverABrokenArchive(t *testing.T) {
	t.Parallel()
	files := fixtureFiles(t, "7z-single")
	backend, document := postCut(t, "uneven", "", files, func(data []byte) [][]byte {
		return [][]byte{data[:32768], data[32768 : 32768+16384], data[32768+16384:]}
	})
	_, outcome, err := parseAndProcess(t.Context(), backend.parser(), "release.nzb", document)
	if err == nil || !strings.Contains(err.Error(), "was posted at byte 49152, not at 65536") {
		t.Fatalf("error = %v, want the misplaced article named", err)
	}
	if outcome.Verdict != VerdictNone {
		t.Fatalf("outcome = %+v, want no verdict on a valid archive", outcome)
	}
}

func TestOnlyArticlesAtTheirPlaceProveADamagedArchive(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		change func(meta *nntp.YencMetadata)
		want   Verdict
	}{
		"posted where the layout puts it": {func(*nntp.YencMetadata) {}, VerdictArchiveBroken},
		"no position":                     {func(meta *nntp.YencMetadata) { meta.Begin = 0 }, VerdictNone},
		"position of the first article":   {func(meta *nntp.YencMetadata) { meta.Begin = 1 }, VerdictNone},
		"another position":                {func(meta *nntp.YencMetadata) { meta.Begin++ }, VerdictNone},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := archiveSite{dir: "7z-single", damage: flip(0, -1)}.files(t)
			backend, document := post(t, "place", "", files)
			last := articleID("place", files[0].name, (len(files[0].data)-1)/articleSize)
			changed := backend.articles[last]
			row.change(&changed.meta)
			backend.articles[last] = changed
			_, outcome, err := parseAndProcess(t.Context(), backend.parser(), "release.nzb", document)
			if err == nil || outcome.Verdict != row.want {
				t.Fatalf("outcome = %+v, error = %v, want %v", outcome, err, row.want)
			}
		})
	}
}

func TestReadAuditComparesTheWholeArticle(t *testing.T) {
	t.Parallel()
	const first, last = "first@x", "last@x"
	volumes := []archiveVolume{{segments: []storage.NZBSegment{
		{MessageID: first, Bytes: 10}, {MessageID: last, StartOffset: 10, Bytes: 5},
	}}}
	for _, row := range []struct {
		id           string
		size         int64
		refused, bad bool
	}{
		{first, 10, false, false},
		{first, 9, true, false},
		{first, 11, true, false},
		{last, 5, false, false},
		{last, 4, true, false},
		{last, 6, false, true},
		{"unknown@x", 99, false, true},
	} {
		source := scriptSource{tb: t, header: func(id string) (*nntp.YencMetadata, error) {
			return &nntp.YencMetadata{Begin: map[string]int64{first: 1, last: 11}[id]}, nil
		}}
		audit := &readAudit{}
		audit.expect(volumes)
		err := audit.check(t.Context(), source, row.id, row.size)
		if (err != nil) != row.refused || audit.failed.Load() != row.bad {
			t.Errorf("%s with %d bytes: error = %v, unverified = %v, want %v and %v",
				row.id, row.size, err, audit.failed.Load(), row.refused, row.bad)
		}
	}
}
