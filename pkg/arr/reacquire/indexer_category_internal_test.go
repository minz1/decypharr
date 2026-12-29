package reacquire

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/arr"
)

func TestACategoryThatIsNotAnArrIsNotIndexed(t *testing.T) {
	t.Parallel()
	for _, category := range []string{"bindery", "custom-tv"} {
		t.Run(category, func(t *testing.T) {
			t.Parallel()
			arrs := arr.New(config.NewStore(&config.Config{}), nil, zerolog.Nop())
			var logs bytes.Buffer
			g := newTestGroup(t)
			indexer := NewIndexer(
				g, arrs, failingManagedCatalog{}, new(recordingBindingWriter), t.TempDir(), zerolog.New(&logs),
			)
			indexer.state = indexerRunning

			if indexer.ReindexEntry(category, "entry") {
				t.Error("ReindexEntry = true for a category that is not an Arr")
			}
			indexer.handle(t.Context(), indexRequest{arrName: category, entryID: "entry"})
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
