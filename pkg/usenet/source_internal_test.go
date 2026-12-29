package usenet

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
)

const testFileID = "file-1"

func testManifests(t *testing.T) *meta.Store {
	t.Helper()
	held, err := meta.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	return held
}

func addManifest(t *testing.T, held *meta.Store, id string, file meta.File) Source {
	t.Helper()
	if err := held.Write(meta.Manifest{ID: id, Name: id, TotalSize: file.Size, Files: []meta.File{file}}); err != nil {
		t.Fatal(err)
	}
	return sourceOf(id, file)
}

func sourceOf(id string, file meta.File) Source {
	return Source{MetaID: id, FileID: testFileID, Files: []store.LibraryFileSnapshot{{
		ID: testFileID, Name: file.Name, RelPath: file.Name, SizeBytes: file.Size,
	}}}
}

func unprovenMissReply(command, _ string) string {
	if command == "BODY" {
		return "423 no such article number"
	}
	return ""
}
