package outbox_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	providerName = "realdebrid"
	account      = "acct"
	sonarr       = "sonarr"
	radarr       = "radarr"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) CatchUp(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.After(c.now) {
		c.now = t
	}
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fakeArr struct {
	mu         sync.Mutex
	failed     []arr.FailGrabRequest
	reacquired []arr.ReacquireRequest
	restored   []int
	imports    []arr.ImportedFile
	lookup     arr.DeliveryKind
	result     arr.DeliveryKind
	onFail     func(context.Context, arr.FailGrabRequest)
}

func (f *fakeArr) FailGrab(ctx context.Context, request arr.FailGrabRequest) arr.DeliveryResult {
	f.mu.Lock()
	f.failed = append(f.failed, request)
	hook, result := f.onFail, f.result
	f.mu.Unlock()
	if hook != nil {
		hook(ctx, request)
	}
	if confirmed := request.Confirm(ctx); !confirmed.Done() {
		return confirmed
	}
	return arr.DeliveryResult{Kind: result, Reason: "scripted"}
}

func (f *fakeArr) ImportedFiles(context.Context, string) ([]arr.ImportedFile, arr.DeliveryResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.imports), arr.DeliveryResult{Kind: f.lookup}
}

func (f *fakeArr) RestoreMonitoring(_ context.Context, episodeIDs []int) arr.DeliveryResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(episodeIDs) > 0 {
		f.restored = append(f.restored, episodeIDs...)
	}
	return arr.DeliveryResult{Kind: arr.Delivered}
}

func (f *fakeArr) Reacquire(_ context.Context, request arr.ReacquireRequest) arr.DeliveryResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reacquired = append(f.reacquired, request)
	return arr.DeliveryResult{Kind: f.result}
}

func (f *fakeArr) failures() []arr.FailGrabRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.failed)
}

func (f *fakeArr) reacquisitions() []arr.ReacquireRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reacquired)
}

type fakeProvider struct {
	mu      sync.Mutex
	script  []func(outcome.PlacementContext) outcome.Observation
	deleted []outcome.PlacementContext
}

func (f *fakeProvider) Provider() string { return providerName }

func (f *fakeProvider) AccountID() string { return account }

func (f *fakeProvider) DeleteTorrent(_ context.Context, placement outcome.PlacementContext) outcome.Observation {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, placement)
	if len(f.script) == 0 {
		return outcome.ConfirmedAbsent(placement, "deleted")
	}
	answer := f.script[0]
	f.script = f.script[1:]
	return answer(placement)
}

func (f *fakeProvider) deletes() []outcome.PlacementContext {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deleted)
}

type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) entries(tb testing.TB, message string) []map[string]any {
	tb.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for line := range strings.Lines(l.buf.String()) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			tb.Fatalf("log line %q: %v", line, err)
		}
		if entry["message"] == message {
			out = append(out, entry)
		}
	}
	return out
}

type harness struct {
	tb       testing.TB
	path     string
	root     string
	store    *store.Store
	clock    *clock
	arr      *fakeArr
	provider *fakeProvider
	logs     *logs
}

func newHarness(tb testing.TB) *harness {
	tb.Helper()
	dir := tb.TempDir()
	h := &harness{
		tb: tb, path: filepath.Join(dir, "core.db"), root: filepath.Join(dir, "downloads"),
		clock:    &clock{now: time.Unix(1_800_000_000, 0).UTC()},
		arr:      &fakeArr{lookup: arr.Delivered, result: arr.Delivered},
		provider: &fakeProvider{}, logs: &logs{},
	}
	h.open()
	return h
}

func (h *harness) open() {
	h.tb.Helper()
	opened, err := store.Open(h.tb.Context(), h.path)
	if err != nil {
		h.tb.Fatal(err)
	}
	h.tb.Cleanup(func() { _ = opened.Close() })
	h.store = opened
}

func (h *harness) reopen() {
	h.tb.Helper()
	if err := h.store.Close(); err != nil {
		h.tb.Fatal(err)
	}
	h.open()
}

func registry(tb testing.TB, autoFail bool) profile.Registry {
	tb.Helper()
	built, err := profile.NewRegistry([]profile.Profile{
		{
			Name: sonarr, Category: "tv", DownloadAction: profile.ActionSymlink,
			Arr: &profile.ArrConfig{
				Type: profile.ArrSonarr, Host: "http://sonarr:8989", APIKeyEnv: "KEY", AutoFailBadReleases: autoFail,
			},
		},
		{Name: "bindery", Category: "books", DownloadAction: profile.ActionDownload},
		{
			Name: radarr, Category: "movies", DownloadAction: profile.ActionSymlink,
			Arr: &profile.ArrConfig{
				Type: profile.ArrRadarr, Host: "http://radarr:7878", APIKeyEnv: "KEY", AutoFailBadReleases: autoFail,
			},
		},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return built
}

func (h *harness) config() outbox.Config {
	h.tb.Helper()
	return outbox.Config{
		Store: h.store, Profiles: registry(h.tb, true), Arrs: map[string]outbox.ArrClient{sonarr: h.arr},
		Providers: []outbox.ProviderClient{h.provider}, DownloadsRoot: h.root, Now: h.clock.Now,
		Logger: zerolog.New(h.logs),
	}
}

func (h *harness) executor(edits ...func(*outbox.Config)) *outbox.Executor {
	h.tb.Helper()
	config := h.config()
	for _, edit := range edits {
		edit(&config)
	}
	built, err := outbox.New(config)
	if err != nil {
		h.tb.Fatal(err)
	}
	return built
}

func (h *harness) drain(e *outbox.Executor) {
	h.tb.Helper()
	if err := e.Drain(h.tb.Context()); err != nil {
		h.tb.Fatal(err)
	}
}

func (h *harness) intents(kind grab.IntentKind) []store.OutboxIntent {
	h.tb.Helper()
	found, err := h.store.ListIntents(h.tb.Context(), store.OutboxFilter{Kinds: []grab.IntentKind{kind}})
	if err != nil {
		h.tb.Fatal(err)
	}
	return found
}

func (h *harness) only(kind grab.IntentKind) store.OutboxIntent {
	h.tb.Helper()
	found := h.intents(kind)
	if len(found) != 1 {
		h.tb.Fatalf("%s intents = %+v, want one", kind, found)
	}
	return found[0]
}

func (h *harness) expectState(kind grab.IntentKind, want store.IntentState) store.OutboxIntent {
	h.tb.Helper()
	got := h.only(kind)
	if got.State != want {
		h.tb.Errorf("%s intent is %s (%q), want %s", kind, got.State, got.LastError, want)
	}
	return got
}

func (h *harness) enqueue(intent grab.Intent) store.OutboxIntent {
	h.tb.Helper()
	kept, err := h.store.EnqueueIntent(h.tb.Context(),
		store.OutboxIntent{Intent: intent, CreatedAt: h.clock.Now()})
	if err != nil {
		h.tb.Fatal(err)
	}
	return kept
}

func (h *harness) admit(id string, protocol grab.Protocol) grab.State {
	h.tb.Helper()
	return h.admitFor(sonarr, id, protocol)
}

func (h *harness) admitFor(owner, id string, protocol grab.Protocol) grab.State {
	h.tb.Helper()
	st, err := grab.New(grab.NewParams{
		ID: id, LookupKey: "hash-" + id, Protocol: protocol, ReleaseName: "Release " + id, At: h.clock.Now(),
		Admission: grab.Admission{
			ProfileName: owner, Category: "tv", DownloadAction: profile.ActionSymlink, OwningArr: owner,
			DownloadDir: filepath.Join(h.root, "tv", id),
		},
	})
	if err != nil {
		h.tb.Fatal(err)
	}
	created, err := h.store.CreateGrab(h.tb.Context(), st, "")
	if err != nil {
		h.tb.Fatal(err)
	}
	return created.State
}

func (h *harness) step(from grab.State, event grab.Event) grab.State {
	h.tb.Helper()
	next, intents, err := grab.Transition(from, event)
	if err != nil {
		h.tb.Fatal(err)
	}
	done, err := h.store.CommitTransition(context.WithoutCancel(h.tb.Context()),
		store.CommitTransitionParams{From: from, Next: next, Intents: intents, At: h.clock.Now()})
	if err != nil {
		h.tb.Fatal(err)
	}
	h.clock.CatchUp(done.Grab.State.UpdatedAt)
	return done.Grab.State
}

func (h *harness) attach(id, torrentID string) grab.State {
	h.tb.Helper()
	st := h.step(h.admit(id, grab.ProtocolTorrent), grab.SubmitStarted{At: h.clock.Now()})
	done, err := h.store.AttachPlacement(h.tb.Context(), h.placement(st, torrentID))
	if err != nil {
		h.tb.Fatal(err)
	}
	return done.Grab.State
}

func (h *harness) placement(from grab.State, torrentID string) store.AttachPlacementParams {
	return store.AttachPlacementParams{
		From: from, Provider: providerName, AccountID: account, ProviderTorrentID: torrentID,
		ProviderPhase: grab.ProviderQueued, AddedAt: h.clock.Now(), At: h.clock.Now(),
	}
}

func (h *harness) rejectHeld(st grab.State) {
	h.tb.Helper()
	seen := outcome.PlacementContext{Provider: providerName}
	h.step(st, grab.ProviderObserved{
		Placement: st.Active, Observation: outcome.ProviderRejected(seen, "infringing"), At: h.clock.Now(),
	})
}

func (h *harness) rejected(id string) grab.State {
	h.tb.Helper()
	st := h.step(h.admit(id, grab.ProtocolTorrent), grab.SubmitStarted{At: h.clock.Now()})
	seen := outcome.PlacementContext{Provider: providerName}
	return h.step(st, grab.SubmitObserved{
		Observation: outcome.ProviderRejected(seen, "infringing"), At: h.clock.Now(),
	})
}

type inProcess struct{ handler http.Handler }

func (d inProcess) DoNoRedirect(request *http.Request) (*http.Response, error) { return d.Do(request) }

func (d inProcess) Do(request *http.Request) (*http.Response, error) {
	if request.Body == nil {
		request.Body = http.NoBody
	}
	recorder := httptest.NewRecorder()
	d.handler.ServeHTTP(recorder, request)
	response := recorder.Result()
	response.Request = request
	return response, nil
}

func arrClient(tb testing.TB, host string, doer arr.Doer) *arr.Client {
	tb.Helper()
	client, err := arr.NewClient(arr.Config{
		Name: sonarr, Type: profile.ArrSonarr, Host: host, APIKey: "key", HTTP: doer, Logger: zerolog.Nop(),
	})
	if err != nil {
		tb.Fatal(err)
	}
	return client
}
