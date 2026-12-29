package reacquire

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/arr"
)

func TestACategoryThatIsNotAnArrIsDroppedQuietly(t *testing.T) {
	t.Parallel()
	for _, category := range []string{"bindery", "custom-tv", "custom-movies"} {
		t.Run(category, func(t *testing.T) {
			t.Parallel()
			arrs := arr.New(config.NewStore(&config.Config{}), nil, zerolog.Nop())
			var logs bytes.Buffer
			g := newTestGroup(t)
			indexer := NewIndexer(
				g, arrs, failingManagedCatalog{}, new(recordingBindingWriter), t.TempDir(), zerolog.New(&logs),
			)
			indexer.state = indexerRunning
			if !indexer.ReindexEntry(category, "entry") {
				t.Fatal("ReindexEntry = false; the lookup belongs to the worker")
			}
			request, ok := indexer.nextRequest()
			if !ok {
				t.Fatal("nothing queued")
			}

			indexer.handle(t.Context(), request)
			stopGroup(g)

			indexer.mu.Lock()
			defer indexer.mu.Unlock()
			if len(indexer.queue) != 0 || len(indexer.waits) != 0 {
				t.Errorf("queue = %#v, waits = %d; want nothing scheduled", indexer.queue, len(indexer.waits))
			}
			if strings.Contains(logs.String(), `"level":"warn"`) {
				t.Errorf("logs = %s; want no warning", logs.String())
			}
		})
	}
}

func TestAnArrRegisteredAfterTheRequestIsStillIndexed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	libraryPath := filepath.Join(dir, "library", "Movie.mkv")
	if err := os.MkdirAll(filepath.Dir(libraryPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "managed", "Movie.Release", "movie.mkv"), libraryPath); err != nil {
		t.Fatal(err)
	}
	server := exactHistoryRadarr(t, "download", libraryPath)
	arrs := arr.New(config.NewStore(&config.Config{}), nil, zerolog.Nop())
	managed := []ManagedFile{{
		EntryID: "entry", EntryFolder: "Movie.Release", FileID: "file", FileName: "movie.mkv", DownloadID: "download",
	}}
	writer := new(recordingBindingWriter)
	g := newTestGroup(t)
	t.Cleanup(func() { stopGroup(g) })
	indexer := NewIndexer(
		g, arrs, fixedManagedCatalog(managed), writer, filepath.Join(dir, "managed"), zerolog.Nop(),
	)
	indexer.state = indexerRunning
	if !indexer.ReindexEntry("radarr", "entry") {
		t.Fatal("ReindexEntry = false before the Arr was registered")
	}

	arrs.AddOrUpdate(arr.Arr{Name: "radarr", Host: server.URL, Token: "secret", Type: arr.Radarr, ImportWebhook: true})
	request, ok := indexer.nextRequest()
	if !ok {
		t.Fatal("nothing queued")
	}
	indexer.handle(t.Context(), request)

	if len(writer.upserts) != 1 {
		t.Fatalf("upserts = %#v; want the entry matched", writer.upserts)
	}
}
