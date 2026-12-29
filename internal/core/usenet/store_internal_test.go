package usenet

import (
	"bytes"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
)

func publishTo(t *testing.T, s *site, writer ManifestWriter) PipelineResult {
	t.Helper()
	pipeline, err := NewPipeline(s.source, writer, Config{})
	if err != nil {
		t.Fatal(err)
	}
	request := Request{ID: "meta-1", Filename: "Release{{secret}}.nzb", Content: s.document(), Rules: rules()}
	return pipeline.Run(t.Context(), request)
}

func sameContent(t *testing.T, s *site, got, want meta.Manifest) {
	t.Helper()
	if len(want.Files) == 0 || len(got.Files) != len(want.Files) || got.TotalSize != want.TotalSize {
		t.Fatalf("read %d files of %d bytes, want %+v", len(got.Files), got.TotalSize, want)
	}
	for i := range got.Files {
		if !bytes.Equal(s.content(got.Files[i]), s.content(want.Files[i])) {
			t.Fatalf("%s: content differs after the round trip", got.Files[i].Name)
		}
	}
}

func TestAPublishedManifestReadsBackFromDisk(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"rar5-aes", "7z-multi", "rar5-files"} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			s.postSet(load(t, dir))
			want := s.run("Release{{secret}}.nzb").manifest
			store, err := meta.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			read, err := store.Read(publishTo(t, s, store).NZBMetaID)
			if err != nil {
				t.Fatal(err)
			}
			sameContent(t, s, read, want)
		})
	}
}
