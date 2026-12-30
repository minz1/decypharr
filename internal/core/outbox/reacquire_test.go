package outbox_test

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const itemID = "c0ffee"

func (h *harness) publish(id string, files ...store.LibraryFile) {
	h.tb.Helper()
	item, err := h.store.PublishLibraryItem(h.tb.Context(), store.PublishLibraryItemParams{
		ID: id, Protocol: grab.ProtocolTorrent, Name: "Show", Category: "tv", MountPath: "/mnt/" + id,
		Active: key(), Files: files,
		Placements:  []store.LibraryPlacement{{Key: key()}},
		PublishedAt: h.clock.Now(),
	})
	if err != nil {
		h.tb.Fatal(err)
	}
	h.mark(item, true)
}

func (h *harness) mark(item store.LibraryItemSnapshot, bad bool) {
	h.tb.Helper()
	h.clock.CatchUp(item.UpdatedAt)
	_, err := h.store.MarkLibraryItemBad(h.tb.Context(), item.ID, bad, item.UpdatedAt, h.clock.Now())
	if err != nil {
		h.tb.Fatal(err)
	}
}

func reacquireOf(fileID string) grab.Intent {
	return grab.ReacquireLibraryFile(sonarr, providerName, itemID, fileID, "repair-1", "the file is missing")
}

func episode(file, rel string) store.LibraryFile {
	return store.LibraryFile{ID: file, Name: rel, RelPath: rel, SizeBytes: 1}
}

func imported(historyID, fileID, mediaID int, dropped string) arr.ImportedFile {
	return arr.ImportedFile{HistoryID: historyID, FileID: fileID, MediaID: mediaID, DroppedPath: dropped}
}

type library struct {
	mu   sync.Mutex
	seen []string
}

func (l *library) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, r.Method+" "+r.URL.Path+" "+string(body))
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v3/history":
		record := func(id, episode, file, name string) string {
			return `{"id":` + id + `,"downloadId":"C0FFEE","eventType":"downloadFolderImported","episodeId":` +
				episode + `,"data":{"fileId":"` + file + `","droppedPath":"/downloads/tv/g/` + name + `"}}`
		}
		_, _ = io.WriteString(w, `{"totalRecords":3,"records":[`+record("7", "101", "31", "e01.mkv")+`,`+
			record("8", "102", "32", "e02.mkv")+`,`+record("9", "103", "32", "e02.mkv")+`]}`)
	case "GET /api/v3/episode":
		_, _ = io.WriteString(w, `[]`)
	case "GET /api/v3/command":
		_, _ = io.WriteString(w, `[]`)
	}
}

func (l *library) requests() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.seen)
}

func TestReacquireDeletesTheImportedFileAndSearchesItsEpisodes(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.publish(itemID, episode("f1", "e01.mkv"), episode("f2", "e02.mkv"))
	h.enqueue(reacquireOf("f2"))
	remote := &library{}
	h.drain(h.executor(func(c *outbox.Config) {
		c.Arrs = map[string]outbox.ArrClient{sonarr: arrClient(t, "http://sonarr", inProcess{remote})}
	}))
	h.expectState(grab.IntentArrReacquire, store.IntentDone)
	want := []string{
		"GET /api/v3/history ",
		"GET /api/v3/episode ",
		"DELETE /api/v3/episodefile/32 ",
		"GET /api/v3/command ",
		`POST /api/v3/command {"episodeIds":[102,103],"name":"EpisodeSearch"}`,
	}
	if got := remote.requests(); !slices.Equal(got, want) {
		t.Errorf("requests = %q, want %q", got, want)
	}
}

func TestReacquireCancelsIfLibraryRecoversDuringLookup(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.publish(itemID, episode("f1", "e01.mkv"))
	h.enqueue(reacquireOf("f1"))
	var deletes int
	remote := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/history":
			_, _ = io.WriteString(w, `{"totalRecords":1,"records":[{"id":7,"downloadId":"C0FFEE",`+
				`"eventType":"downloadFolderImported","episodeId":101,`+
				`"data":{"fileId":"31","droppedPath":"/downloads/tv/g/e01.mkv"}}]}`)
		case "GET /api/v3/episode":
			item, found, err := h.store.GetLibraryItem(t.Context(), itemID)
			if err != nil || !found {
				t.Fatalf("get item: %v (%v)", err, found)
			}
			h.mark(item, false)
			_, _ = io.WriteString(w, `[{"id":101,"monitored":true}]`)
		case "DELETE /api/v3/episodefile/31":
			deletes++
		}
	})
	h.drain(h.executor(func(c *outbox.Config) {
		c.Arrs = map[string]outbox.ArrClient{sonarr: arrClient(t, "http://sonarr", inProcess{remote})}
	}))
	if deletes != 0 {
		t.Errorf("deleted %d files after library item recovered", deletes)
	}
	h.expectState(grab.IntentArrReacquire, store.IntentCancelled)
}

func TestReacquireDeletesOnlyTheFileItCanName(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		rel     string
		imports []arr.ImportedFile
		file    int
	}{
		"by base name": {"e01.mkv", []arr.ImportedFile{imported(1, 31, 1, "/dl/x/e01.mkv")}, 31},
		"by folder": {"b/01.flac", []arr.ImportedFile{
			imported(1, 31, 1, "/dl/x/a/01.flac"), imported(2, 32, 2, "/dl/x/b/01.flac"),
		}, 32},
		"the newest import": {"e01.mkv", []arr.ImportedFile{
			imported(9, 40, 1, "/dl/e01.mkv"), imported(3, 31, 1, "/dl/e01.mkv"),
		}, 40},
		"a windows path": {"e01.mkv", []arr.ImportedFile{imported(1, 31, 1, `C:\dl\e01.mkv`)}, 31},
		"never imported": {"e01.mkv", []arr.ImportedFile{imported(1, 31, 1, "/dl/e02.mkv")}, 0},
		"ambiguous": {"01.flac", []arr.ImportedFile{
			imported(1, 31, 1, "/dl/x/01.flac"), imported(2, 32, 2, "/dl/y/01.flac"),
		}, 0},
		"root file ignores nested historical import": {"01.flac", []arr.ImportedFile{
			imported(1, 31, 1, "/dl/"+itemID+"/Disc1/01.flac"),
		}, 0},
		"id and item name nested single file": {"Show.S01E01.mkv", []arr.ImportedFile{
			imported(1, 41, 1, "/data/downloads/sonarr/"+itemID+"/Show/Show.S01E01.mkv"),
		}, 41},
		"id and item name nested subfolder": {"Disc1/01.flac", []arr.ImportedFile{
			imported(1, 42, 1, "/data/downloads/lidarr/"+itemID+"/Show/Disc1/01.flac"),
		}, 42},
		"id and item name still rejects nested historical import for root file": {"01.flac", []arr.ImportedFile{
			imported(1, 43, 1, "/data/downloads/lidarr/"+itemID+"/Show/Disc1/01.flac"),
		}, 0},
		"inner directory named like the item does not replace the id boundary": {"01.flac", []arr.ImportedFile{
			imported(1, 44, 1, "/dl/"+itemID+"/Disc2/Show/01.flac"),
		}, 0},
		"legacy wrapper above a same-named subfolder": {"Show/01.flac", []arr.ImportedFile{
			imported(1, 45, 1, "/dl/"+itemID+"/Show/Show/01.flac"),
		}, 45},
		"v3 layout under the id boundary": {"Show/01.flac", []arr.ImportedFile{
			imported(1, 46, 1, "/dl/"+itemID+"/Show/01.flac"),
		}, 46},
		"two legacy wrappers are not one wrapper": {"01.flac", []arr.ImportedFile{
			imported(1, 47, 1, "/dl/"+itemID+"/Show/Show/01.flac"),
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.publish(itemID, episode("f1", test.rel))
			h.enqueue(reacquireOf("f1"))
			h.arr.imports = test.imports
			h.drain(h.executor())
			got := h.arr.reacquisitions()
			if test.file == 0 {
				if len(got) != 0 {
					t.Errorf("reacquired %+v", got)
				}
				h.expectState(grab.IntentArrReacquire, store.IntentDead)
				return
			}
			if len(got) != 1 || got[0].Progress.FileID != test.file {
				t.Errorf("reacquired %+v, want file %d", got, test.file)
			}
			h.expectState(grab.IntentArrReacquire, store.IntentDone)
		})
	}
}

func TestReacquireOutcomes(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		file           string
		lookup, result arr.DeliveryKind
		edit           func(*outbox.Config)
		want           store.IntentState
		calls          int
	}{
		"the file is gone": {"f9", arr.Delivered, arr.Delivered, nil, store.IntentCancelled, 0},
		"no client": {"f1", arr.Delivered, arr.Delivered, func(c *outbox.Config) { c.Arrs = nil },
			store.IntentCancelled, 0},
		"lookup down":     {"f1", arr.Retryable, arr.Delivered, nil, store.IntentPending, 0},
		"lookup refused":  {"f1", arr.Permanent, arr.Delivered, nil, store.IntentDead, 0},
		"already handled": {"f1", arr.Delivered, arr.AlreadyHandled, nil, store.IntentDone, 1},
		"arr down":        {"f1", arr.Delivered, arr.Retryable, nil, store.IntentPending, 1},
		"arr auth":        {"f1", arr.Delivered, arr.AuthError, nil, store.IntentPending, 1},
		"arr refuses":     {"f1", arr.Delivered, arr.Permanent, nil, store.IntentDead, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.publish(itemID, episode("f1", "e01.mkv"))
			h.enqueue(reacquireOf(test.file))
			h.arr.imports = []arr.ImportedFile{imported(1, 31, 1, "/dl/e01.mkv")}
			h.arr.lookup, h.arr.result = test.lookup, test.result
			var edits []func(*outbox.Config)
			if test.edit != nil {
				edits = append(edits, test.edit)
			}
			h.drain(h.executor(edits...))
			h.expectState(grab.IntentArrReacquire, test.want)
			if got := h.arr.reacquisitions(); len(got) != test.calls {
				t.Errorf("reacquired %+v, want %d calls", got, test.calls)
			}
		})
	}
}

func TestAnOldFailureNeverDeletesAFileThatRecovered(t *testing.T) {
	t.Parallel()
	for name, between := range map[string]func(h *harness, item store.LibraryItemSnapshot) store.LibraryItemSnapshot{
		"the item recovered and broke again": func(
			h *harness, item store.LibraryItemSnapshot,
		) store.LibraryItemSnapshot {
			h.mark(item, false)
			return h.item()
		},
		"only this file recovered": func(h *harness, item store.LibraryItemSnapshot) store.LibraryItemSnapshot {
			h.clock.Advance(time.Second)
			after, err := h.store.RecordLibraryHealth(h.tb.Context(), store.LibraryHealth{
				ItemID: itemID, Bad: true, Healthy: []string{"f1"}, ExpectedUpdatedAt: item.UpdatedAt,
				UpdatedAt: h.clock.Now(),
			})
			if err != nil {
				h.tb.Fatal(err)
			}
			return after
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.publish(itemID, episode("f1", "e01.mkv"), episode("f2", "e02.mkv"))
			h.arr.imports = []arr.ImportedFile{imported(1, 31, 1, "/dl/e01.mkv"), imported(2, 32, 2, "/dl/e02.mkv")}
			old := h.enqueue(reacquireOf("f1"))
			item := between(h, h.item())
			h.mark(item, true)
			fresh := h.enqueue(reacquireOf("f2"))
			h.drain(h.executor())
			got := h.arr.reacquisitions()
			if len(got) != 1 || got[0].Progress.FileID != 32 {
				t.Errorf("reacquired %+v, want only the file that is broken now", got)
			}
			for id, want := range map[int64]store.IntentState{
				old.ID: store.IntentCancelled, fresh.ID: store.IntentDone,
			} {
				if held, _, err := h.store.GetIntent(t.Context(), id); err != nil || held.State != want {
					t.Errorf("intent %d is %s, %v; want %s", id, held.State, err, want)
				}
			}
		})
	}
}

func TestAFailureOfAnotherSourceIsWithdrawn(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*grab.Intent){
		"placement": func(i *grab.Intent) {
			i.LibraryPlacement = grab.PlacementKey{Provider: providerName, AccountID: account, ProviderTorrentID: "old"}
		},
		"manifest": func(i *grab.Intent) { i.NZBMetaID = "old" },
	} {
		h := newHarness(t)
		h.publish(itemID, episode("f1", "e01.mkv"))
		h.arr.imports = []arr.ImportedFile{imported(1, 31, 1, "/dl/e01.mkv")}
		intent := reacquireOf("f1")
		edit(&intent)
		h.enqueue(intent)
		h.drain(h.executor())
		h.expectState(grab.IntentArrReacquire, store.IntentCancelled)
		if got := h.arr.reacquisitions(); len(got) != 0 {
			t.Errorf("another %s: reacquired %+v", name, got)
		}
	}
}

func TestReacquireCancelsIfOnlyItsFileRecoversDuringLookup(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.publish(itemID, episode("f1", "e01.mkv"), episode("f2", "e02.mkv"))
	h.enqueue(reacquireOf("f2"))
	remote := &library{}
	recovering := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/episode" {
			item := h.item()
			h.clock.Advance(time.Second)
			if _, err := h.store.RecordLibraryHealth(t.Context(), store.LibraryHealth{
				ItemID: itemID, Bad: true, Healthy: []string{"f2"}, ExpectedUpdatedAt: item.UpdatedAt,
				UpdatedAt: h.clock.Now(),
			}); err != nil {
				t.Error(err)
			}
		}
		remote.ServeHTTP(w, r)
	})
	h.drain(h.executor(func(c *outbox.Config) {
		c.Arrs = map[string]outbox.ArrClient{sonarr: arrClient(t, "http://sonarr", inProcess{recovering})}
	}))
	h.expectState(grab.IntentArrReacquire, store.IntentCancelled)
	for _, request := range remote.requests() {
		if strings.HasPrefix(request, http.MethodDelete) {
			t.Errorf("sent %q after the file recovered", request)
		}
	}
}

func (h *harness) item() store.LibraryItemSnapshot {
	h.tb.Helper()
	item, found, err := h.store.GetLibraryItem(h.tb.Context(), itemID)
	if err != nil || !found {
		h.tb.Fatalf("item %s: %v, %v", itemID, found, err)
	}
	return item
}
