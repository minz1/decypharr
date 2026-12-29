package share

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
)

func TestAShareHandleGoesStaleWhenItsFileIsReplaced(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		held, shelf := librarytest.Open(t, library.Config{
			Links: library.NewLinks(nil, time.Now, zerolog.Nop()), StreamClient: &http.Client{},
		}, librarytest.Item("old", "Movie", librarytest.File("a.mkv", 10)))
		go func() { _ = held.Watch(t.Context()) }()
		looked, err := held.GetTorrentFile("Movie", "a.mkv")
		if err != nil {
			t.Fatal(err)
		}
		source := &streamer{ctx: t.Context(), library: held}
		file, err := source.open(looked, fileInfo(makeNode(looked)))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()

		shelf.Put(librarytest.Item("new", "Movie", librarytest.File("a.mkv", 10)))
		if err = held.RemoveEntry(t.Context(), looked, "upgraded"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if now, lookupErr := held.GetTorrentFile("Movie", "a.mkv"); lookupErr != nil || now.ItemID() != "new" {
			t.Fatalf("the path holds %+v, %v, want the new release", now, lookupErr)
		}
		if _, err = file.Read(make([]byte, 4)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("reading the old handle = %v, want it gone", err)
		}
	})
}

type staticLinkDebrid struct {
	provider.Client

	links map[string]string
}

func (staticLinkDebrid) Provider() string  { return librarytest.Provider }
func (staticLinkDebrid) AccountID() string { return librarytest.Provider }

func (d staticLinkDebrid) Poll(_ context.Context, placement outcome.PlacementContext) provider.PollResult {
	return provider.PollResult{
		Observation:   outcome.Ready(placement),
		DownloadLinks: []provider.File{provider.NewFile("1", "a.mkv", 64, placement.ProviderTorrentID)},
	}
}

func (d staticLinkDebrid) ResolveLink(
	_ context.Context, placement outcome.PlacementContext, locator string,
) (string, outcome.Observation) {
	return d.links[locator], outcome.Ready(placement)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func staticStreamClient(oldBody, newBody []byte) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch req.URL.Path {
		case "/old":
			http.ServeContent(rec, req, "a.mkv", time.Unix(100, 0), bytes.NewReader(oldBody))
		case "/new":
			http.ServeContent(rec, req, "a.mkv", time.Unix(100, 0), bytes.NewReader(newBody))
		default:
			http.NotFound(rec, req)
		}
		return rec.Result(), nil
	})}
}

func TestACachedShareHandleGoesStaleWhenItsFileIsReplaced(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		oldBody := bytes.Repeat([]byte{'A'}, 64)
		newBody := bytes.Repeat([]byte{'B'}, 64)
		debrid := staticLinkDebrid{links: map[string]string{
			"old": "http://stream.test/old",
			"new": "http://stream.test/new",
		}}
		oldItem := librarytest.Item("old", "Movie", librarytest.File("a.mkv", int64(len(oldBody))))
		newItem := librarytest.Item("new", "Movie", librarytest.File("a.mkv", int64(len(newBody))))

		held, shelf := librarytest.Open(t, library.Config{
			Links:        library.NewLinks([]library.LinkAccount{{Client: debrid}}, time.Now, zerolog.Nop()),
			StreamClient: staticStreamClient(oldBody, newBody),
		}, oldItem)
		g := task.NewRoot(t.Context(), "test", zerolog.Nop())
		defer func() { _ = g.Stop(context.WithoutCancel(t.Context())) }()
		if err := g.Go("watch", held.Watch); err != nil {
			t.Fatal(err)
		}

		enabled := true
		export, err := NewExport(g, held, config.ShareCache{
			Enabled: &enabled, Dir: dir, MaxSize: "1MB", ChunkSize: "16",
		}, zerolog.Nop())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = export.Close() }()

		f, err := export.FileSystem().OpenFile(t.Context(), "/__all__/Movie/a.mkv", os.O_RDONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		ra, ok := f.(io.ReaderAt)
		if !ok {
			t.Fatal("cached share handle does not implement io.ReaderAt")
		}

		looked, err := held.GetTorrentFile("Movie", "a.mkv")
		if err != nil {
			t.Fatal(err)
		}
		shelf.Put(newItem)
		if err = held.RemoveEntry(t.Context(), looked, "upgraded"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if now, lookupErr := held.GetTorrentFile("Movie", "a.mkv"); lookupErr != nil || now.ItemID() != "new" {
			t.Fatalf("the path holds %+v, %v, want the new release", now, lookupErr)
		}

		buf := make([]byte, 16)
		if _, err = ra.ReadAt(buf, 0); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ReadAt on replaced cached handle = %v (got %q), want fs.ErrNotExist", err, buf)
		}
		if _, err = f.Read(buf); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Read on replaced cached handle = %v (got %q), want fs.ErrNotExist", err, buf)
		}
	})
}
