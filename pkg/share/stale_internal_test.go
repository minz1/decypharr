package share

import (
	"errors"
	"io/fs"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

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
