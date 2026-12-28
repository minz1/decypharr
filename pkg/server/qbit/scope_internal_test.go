package qbit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/manager"
	"github.com/sirrobot01/decypharr/pkg/manager/managertest"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

const (
	sonarrHash = "0123456789abcdef0123456789abcdef0000000a"
	radarrHash = "0123456789abcdef0123456789abcdef0000000b"
)

type scopeCaller struct {
	name, username, password string
	global                   bool
}

func scopeCallers() []scopeCaller {
	return []scopeCaller{
		{name: "arr credentials", username: "http://sonarr:8989", password: "sonarr-token"},
		{name: "global credentials", username: "admin", password: "admin-password", global: true},
	}
}

type scopeHarness struct {
	t      *testing.T
	qbit   *QBit
	routes http.Handler
	caller scopeCaller
}

func newScopeHarness(t *testing.T, useAuth bool, caller scopeCaller) *scopeHarness {
	t.Helper()
	mgr, store := managertest.New(t, func(cfg *config.Config) {
		cfg.UseAuth = useAuth
		cfg.Arrs = []config.Arr{
			{Name: "sonarr", Host: "http://sonarr:8989", Token: "sonarr-token"},
			{Name: "radarr", Host: "http://radarr:7878", Token: "radarr-token"},
		}
	})
	if err := store.Get().SetCredentials("admin", "admin-password"); err != nil {
		t.Fatal(err)
	}
	store.Get().UseAuth = useAuth
	for hash, category := range map[string]string{sonarrHash: "sonarr", radarrHash: "radarr"} {
		if err := mgr.Queue().Add(&storage.Entry{
			InfoHash: hash, Name: category + " release", Category: category, Protocol: config.ProtocolTorrent,
			State: storage.EntryStateError, Status: storage.EntryStatusError, LastError: "no seeders",
		}); err != nil {
			t.Fatal(err)
		}
	}
	q := New(mgr, store, zerolog.Nop())
	return &scopeHarness{t: t, qbit: q, routes: q.Routes(), caller: caller}
}

func (h *scopeHarness) post(path string, form url.Values) {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(h.caller.username, h.caller.password)
	w := httptest.NewRecorder()
	h.routes.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		h.t.Fatalf("%s as %s = %d: %s", path, h.caller.name, w.Code, w.Body.String())
	}
}

func (h *scopeHarness) entry(hash string) *storage.Entry {
	h.t.Helper()
	entry, err := h.qbit.manager.Queue().GetTorrent(hash)
	if err != nil {
		h.t.Fatal(err)
	}
	return entry
}

func TestDeleteAllStaysInTheCallersArr(t *testing.T) {
	t.Parallel()
	for _, useAuth := range []bool{true, false} {
		for _, caller := range scopeCallers() {
			if !useAuth && caller.global {
				continue
			}
			t.Run(caller.name, func(t *testing.T) {
				t.Parallel()
				h := newScopeHarness(t, useAuth, caller)
				h.post("/torrents/delete", url.Values{"hashes": {"all"}})
				h.awaitGone(sonarrHash)
				if caller.global {
					h.awaitGone(radarrHash)
					return
				}
				listed := h.qbit.manager.Queue().ListFilter(
					manager.ListQuery{Protocol: config.ProtocolTorrent, Hashes: []string{radarrHash}}, "", false)
				if len(listed) != 1 {
					t.Error("the radarr entry was deleted or is being deleted")
				}
			})
		}
	}
}

func TestTagHandlersStayInTheCallersArr(t *testing.T) {
	t.Parallel()
	for _, caller := range scopeCallers() {
		for _, hashes := range []string{"all", ""} {
			t.Run(caller.name+" hashes="+hashes, func(t *testing.T) {
				t.Parallel()
				h := newScopeHarness(t, true, caller)
				h.post("/torrents/addTags", url.Values{"hashes": {hashes}, "tags": {"seen"}})
				h.wantTagged("after addTags", true, caller.global)

				h.tagEveryEntry()
				h.post("/torrents/removeTags", url.Values{"hashes": {hashes}, "tags": {"seen"}})
				h.wantTagged("after removeTags", false, !caller.global)
			})
		}
	}
}

func (h *scopeHarness) wantTagged(when string, sonarr, radarr bool) {
	h.t.Helper()
	for hash, want := range map[string]bool{sonarrHash: sonarr, radarrHash: radarr} {
		if got := slices.Contains(h.entry(hash).Tags, "seen"); got != want {
			h.t.Errorf("%s as %s: %s tagged = %t, want %t", when, h.caller.name, h.entry(hash).Category, got, want)
		}
	}
}

func (h *scopeHarness) tagEveryEntry() {
	h.t.Helper()
	for _, hash := range []string{sonarrHash, radarrHash} {
		if err := h.qbit.manager.SetTags(h.t.Context(), hash, []string{"seen"}); err != nil {
			h.t.Fatal(err)
		}
	}
}

func TestSetCategoryAllStaysInTheCallersArr(t *testing.T) {
	t.Parallel()
	for _, caller := range scopeCallers() {
		t.Run(caller.name, func(t *testing.T) {
			t.Parallel()
			h := newScopeHarness(t, true, caller)
			h.post("/torrents/setCategory", url.Values{"hashes": {"all"}, "category": {"sonarr"}})
			want := "radarr"
			if caller.global {
				want = "sonarr"
			}
			if got := h.entry(radarrHash).Category; got != want {
				t.Errorf("radarr entry category = %q for %s, want %q", got, caller.name, want)
			}
		})
	}
}

func (h *scopeHarness) awaitGone(hash string) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), 10*time.Second)
	defer cancel()
	if err := h.qbit.manager.AwaitGone(ctx, hash); err != nil {
		h.t.Errorf("%s was not deleted: %v", hash, err)
	}
}
