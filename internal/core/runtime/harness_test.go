package runtime_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
)

const (
	realdebrid = "realdebrid"
	torbox     = "torbox"
	account    = "main"
	sonarr     = "sonarr"
	hash       = "0123456789abcdef0123456789abcdef01234567"
	otherHash  = "89abcdef0123456789abcdef0123456789abcdef"
	thirdHash  = "76543210fedcba9876543210fedcba9876543210"
	slack      = 500 * time.Millisecond
)

type fakeArr struct {
	mu         sync.Mutex
	failed     []arr.FailGrabRequest
	reacquired []arr.ReacquireRequest
	imports    []arr.ImportedFile
	onFail     func(ctx context.Context, request arr.FailGrabRequest) arr.DeliveryResult
}

func (f *fakeArr) script(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeArr) FailGrab(ctx context.Context, request arr.FailGrabRequest) arr.DeliveryResult {
	f.mu.Lock()
	hook := f.onFail
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, request)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if confirmed := request.Confirm(ctx); !confirmed.Done() {
		return confirmed
	}
	f.failed = append(f.failed, request)
	return arr.DeliveryResult{Kind: arr.Delivered}
}

func (f *fakeArr) ImportedFiles(context.Context, string) ([]arr.ImportedFile, arr.DeliveryResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.imports), arr.DeliveryResult{Kind: arr.Delivered}
}

func (f *fakeArr) RestoreMonitoring(context.Context, []int) arr.DeliveryResult {
	return arr.DeliveryResult{Kind: arr.Delivered}
}

func (f *fakeArr) Reacquire(_ context.Context, request arr.ReacquireRequest) arr.DeliveryResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reacquired = append(f.reacquired, request)
	return arr.DeliveryResult{Kind: arr.Delivered}
}

func (f *fakeArr) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.failed), len(f.reacquired)
}

type fakeProvider struct {
	name string

	mu        sync.Mutex
	next      int
	submitted []provider.SubmitRequest
	polled    []outcome.PlacementContext
	deleted   []outcome.PlacementContext
	onSubmit  func(ctx context.Context, request provider.SubmitRequest, placement outcome.PlacementContext) provider.SubmitResult
	onPoll    func(placement outcome.PlacementContext) provider.PollResult
	onDelete  func(placement outcome.PlacementContext) outcome.Observation
	onList    func() provider.ListResult
	resolved  []string
	onResolve func(placement outcome.PlacementContext) outcome.Observation
}

func (f *fakeProvider) Provider() string { return f.name }

func (f *fakeProvider) AccountID() string { return account }

func (f *fakeProvider) scope() outcome.PlacementContext {
	return outcome.PlacementContext{Provider: f.name, AccountID: account}
}

func (f *fakeProvider) script(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeProvider) Submit(ctx context.Context, request provider.SubmitRequest) provider.SubmitResult {
	f.mu.Lock()
	f.next++
	f.submitted = append(f.submitted, request)
	placement := f.scope()
	placement.ProviderTorrentID = strings.ToUpper(f.name[:1]) + string(rune('0'+f.next))
	placement.AddedAt = time.Now()
	answer := f.onSubmit
	f.mu.Unlock()
	return answer(ctx, request, placement)
}

func (f *fakeProvider) Poll(_ context.Context, placement outcome.PlacementContext) provider.PollResult {
	f.mu.Lock()
	f.polled = append(f.polled, placement)
	answer := f.onPoll
	f.mu.Unlock()
	return answer(placement)
}

func (f *fakeProvider) List(context.Context) provider.ListResult {
	f.mu.Lock()
	answer := f.onList
	f.mu.Unlock()
	if answer != nil {
		return answer()
	}
	return provider.ListResult{Settled: true}
}

func (f *fakeProvider) ResolveLink(
	_ context.Context, placement outcome.PlacementContext, link string,
) (string, outcome.Observation) {
	f.mu.Lock()
	f.resolved = append(f.resolved, link)
	answer := f.onResolve
	f.mu.Unlock()
	if answer != nil {
		if seen := answer(placement); seen.Kind() != outcome.ObsReady {
			return "", seen
		}
	}
	return "https://cdn.example/" + link, outcome.Ready(placement)
}

func (f *fakeProvider) resolvedLinks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.resolved)
}

func (f *fakeProvider) DeleteTorrent(_ context.Context, placement outcome.PlacementContext) outcome.Observation {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, placement)
	if f.onDelete != nil {
		return f.onDelete(placement)
	}
	return outcome.ConfirmedAbsent(placement, "deleted")
}

func (f *fakeProvider) submits() []provider.SubmitRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.submitted)
}

func (f *fakeProvider) polls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.polled)
}

func (f *fakeProvider) deletes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, placement := range f.deleted {
		out = append(out, placement.ProviderTorrentID)
	}
	return out
}

func releaseFiles() []provider.File {
	return []provider.File{
		{ID: "1", Name: "Show.S01E01.mkv", Path: "Season 1/Show.S01E01.mkv", Size: 11, Link: "one"},
		{ID: "2", Name: "Show.S01E01.srt", Path: "Season 1/Show.S01E01.srt", Size: 5, Link: "two"},
	}
}

func filesJSON(tb testing.TB, files []provider.File) string {
	tb.Helper()
	text, err := provider.EncodeFiles(files)
	if err != nil {
		tb.Fatal(err)
	}
	return text
}

func readied(tb testing.TB) func(outcome.PlacementContext) provider.PollResult {
	tb.Helper()
	text := filesJSON(tb, releaseFiles())
	return func(placement outcome.PlacementContext) provider.PollResult {
		return provider.PollResult{
			Observation: outcome.Ready(placement), ProviderPhase: grab.ProviderReady, FilesJSON: text,
		}
	}
}

func downloading(progress float64) func(outcome.PlacementContext) provider.PollResult {
	return func(placement outcome.PlacementContext) provider.PollResult {
		return provider.PollResult{
			Observation: outcome.Downloading(placement, progress), ProviderPhase: grab.ProviderDownloading,
		}
	}
}

func reporting(
	build func(outcome.PlacementContext, string) outcome.Observation, reason string,
) func(outcome.PlacementContext) provider.PollResult {
	return func(placement outcome.PlacementContext) provider.PollResult {
		return provider.PollResult{Observation: build(placement, reason)}
	}
}

type submitFunc = func(
	context.Context, provider.SubmitRequest, outcome.PlacementContext,
) provider.SubmitResult

func acceptedCached(tb testing.TB) submitFunc {
	tb.Helper()
	text := filesJSON(tb, releaseFiles())
	return func(_ context.Context, _ provider.SubmitRequest, placement outcome.PlacementContext) provider.SubmitResult {
		return provider.SubmitResult{
			Observation: outcome.Ready(
				placement,
			),
			Placement:     placement,
			ProviderPhase: grab.ProviderReady,
			FilesJSON:     text,
		}
	}
}

func acceptedQueued(
	_ context.Context, _ provider.SubmitRequest, placement outcome.PlacementContext,
) provider.SubmitResult {
	return provider.SubmitResult{
		Observation: outcome.Queued(placement, 0), Placement: placement, ProviderPhase: grab.ProviderQueued,
	}
}

func refusing(build func(outcome.PlacementContext, string) outcome.Observation, reason string) submitFunc {
	return func(_ context.Context, _ provider.SubmitRequest, placement outcome.PlacementContext) provider.SubmitResult {
		placement.ProviderTorrentID = ""
		return provider.SubmitResult{Observation: build(placement, reason)}
	}
}

type fakeDownloader struct {
	mu     sync.Mutex
	asked  []runtime.DownloadRequest
	answer func(ctx context.Context, request runtime.DownloadRequest, into io.Writer) error
}

func (f *fakeDownloader) Download(ctx context.Context, request runtime.DownloadRequest, into io.Writer) error {
	f.mu.Lock()
	f.asked = append(f.asked, request)
	answer := f.answer
	f.mu.Unlock()
	if answer != nil {
		return answer(ctx, request, into)
	}
	_, err := into.Write(bytes.Repeat([]byte("x"), int(request.File.SizeBytes)))
	return err
}

func (f *fakeDownloader) requests() []runtime.DownloadRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

type fakeReferences struct {
	mu   sync.Mutex
	seen map[string]runtime.Reference
	hook func()
	err  error
}

func (f *fakeReferences) References(
	context.Context, []store.LibraryItemSnapshot,
) (map[string]runtime.Reference, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hook != nil {
		f.hook()
	}
	return f.seen, f.err
}

func (f *fakeReferences) set(itemID string, reference runtime.Reference) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen[itemID] = reference
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type harness struct {
	tb         testing.TB
	dir        string
	downloads  string
	mount      string
	staging    string
	store      *store.Store
	manifests  *meta.Store
	rd         *fakeProvider
	tbx        *fakeProvider
	arr        *fakeArr
	site       *site
	links      *fakeDownloader
	articles   *fakeDownloader
	references *fakeReferences
	logs       *syncBuffer
	config     runtime.Config
	runtime    *runtime.Runtime
	halt       func()
}

func profiles(tb testing.TB) profile.Registry {
	tb.Helper()
	built, err := profile.NewRegistry([]profile.Profile{
		{
			Name: sonarr, Category: "tv", DownloadAction: profile.ActionSymlink, DownloadUncached: true,
			Arr: &profile.ArrConfig{
				Type: profile.ArrSonarr, Host: "http://sonarr:8989", APIKeyEnv: "KEY", AutoFailBadReleases: true,
				ImportWebhook: true,
			},
		},
		{Name: "personal", Category: "manual", DownloadAction: profile.ActionNone},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return built
}

func simulate(t *testing.T, change func(h *harness), body func(t *testing.T, h *harness)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		if change != nil {
			change(h)
		}
		h.start()
		defer h.stop()
		body(t, h)
	})
}

func newHarness(tb testing.TB) *harness {
	tb.Helper()
	dir := tb.TempDir()
	h := &harness{
		tb: tb, dir: dir, downloads: filepath.Join(dir, "downloads"), mount: filepath.Join(dir, "mount", "__all__"),
		staging: filepath.Join(dir, "staging"),
		rd:      &fakeProvider{name: realdebrid, onSubmit: acceptedCached(tb), onPoll: readied(tb)},
		tbx:     &fakeProvider{name: torbox, onSubmit: acceptedCached(tb), onPoll: readied(tb)},
		arr:     &fakeArr{}, site: newSite(tb), links: &fakeDownloader{}, articles: &fakeDownloader{},
		references: &fakeReferences{seen: map[string]runtime.Reference{}}, logs: &syncBuffer{},
	}
	var err error
	if h.store, err = store.Open(tb.Context(), filepath.Join(dir, "core.db")); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = h.store.Close() })
	if h.manifests, err = meta.Open(filepath.Join(dir, "meta")); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = h.manifests.Close() })
	pipeline, err := usenet.NewPipeline(h.site.source, h.manifests, usenet.Config{Connections: 4})
	if err != nil {
		tb.Fatal(err)
	}
	h.config = runtime.Config{
		Store: h.store, Profiles: profiles(tb), DownloadRoot: h.downloads, MountRoot: h.mount,
		Stager: api.NewFileStager(h.staging), Providers: []provider.Client{h.rd},
		Arrs:   map[string]outbox.ArrClient{sonarr: h.arr},
		Usenet: pipeline, Manifests: h.manifests,
		UsenetRules: func(grab.Admission) usenet.Rules { return usenet.Rules{Allowed: []string{"mkv", "srt"}} },
		StreamURL: func(itemID string, file store.LibraryFile) string {
			return "http://decypharr/stream/" + itemID + "/" + file.ID
		},
		LinkDownloader: h.links, UsenetDownloader: h.articles, References: h.references,
		Logger: zerolog.New(h.logs),
	}
	return h
}

func (h *harness) start() {
	h.tb.Helper()
	built, err := runtime.New(h.config)
	if err != nil {
		h.tb.Fatal(err)
	}
	h.runtime = built
	ctx, cancel := context.WithCancel(h.tb.Context())
	var running sync.WaitGroup
	running.Go(func() {
		if runErr := built.Run(ctx); runErr != nil {
			h.tb.Errorf("Run = %v", runErr)
		}
	})
	h.halt = func() {
		cancel()
		running.Wait()
	}
	settle()
}

func (h *harness) stop() {
	if h.halt != nil {
		h.halt()
		h.halt = nil
	}
}

func after(d time.Duration) {
	<-time.After(d)
	settle()
}

func settle() {
	synctest.Wait()
	<-time.After(slack)
	synctest.Wait()
}

func torrentOf(infoHash string) api.AddRequest {
	return api.AddRequest{
		Protocol: grab.ProtocolTorrent, Category: "tv", ReleaseName: "Show.S01E01", InfoHash: infoHash,
		Magnet: "magnet:?xt=urn:btih:" + infoHash,
	}
}

func (h *harness) add(request api.AddRequest) string {
	h.tb.Helper()
	added, err := h.runtime.Commander().Add(h.tb.Context(), request)
	if err != nil || added.Status != api.AddAccepted {
		h.tb.Fatalf("Add = %+v, %v", added, err)
	}
	return added.Grab.State.ID
}

func (h *harness) grab(id string) store.GrabSnapshot {
	h.tb.Helper()
	held, found, err := h.store.GetGrab(h.tb.Context(), id)
	if err != nil || !found {
		h.tb.Fatalf("grab %s: found %v, %v\n%s", id, found, err, h.logs)
	}
	return held
}

func (h *harness) gone(id string) bool {
	h.tb.Helper()
	_, found, err := h.store.GetGrab(h.tb.Context(), id)
	if err != nil {
		h.tb.Fatal(err)
	}
	return !found
}

func (h *harness) expect(id string, phase grab.Phase) store.GrabSnapshot {
	h.tb.Helper()
	held := h.grab(id)
	if held.State.Phase != phase {
		h.tb.Fatalf("the grab is %s (%q), want %s\n%s", held.State.Phase, held.State.FailureReason, phase, h.logs)
	}
	return held
}

func (h *harness) item(id string) store.LibraryItemSnapshot {
	h.tb.Helper()
	item, found, err := h.runtime.LibraryItem(h.tb.Context(), id)
	if err != nil || !found {
		h.tb.Fatalf("library item %s: found %v, %v\n%s", id, found, err, h.logs)
	}
	return item
}

func (h *harness) noItem(id string) {
	h.tb.Helper()
	if _, found, err := h.runtime.LibraryItem(h.tb.Context(), id); err != nil || found {
		h.tb.Errorf("library item %s: found %v, %v; want none", id, found, err)
	}
}

func (h *harness) intents(filter store.OutboxFilter) []string {
	h.tb.Helper()
	held, err := h.runtime.OutboxIntents(h.tb.Context(), filter)
	if err != nil {
		h.tb.Fatal(err)
	}
	var out []string
	for _, intent := range held {
		out = append(out, string(intent.Intent.Kind)+" "+string(intent.State))
	}
	return out
}

func (h *harness) wantIntents(filter store.OutboxFilter, want ...string) {
	h.tb.Helper()
	if got := h.intents(filter); !slices.Equal(got, want) {
		h.tb.Errorf("the outbox holds %q, want %q\n%s", got, want, h.logs)
	}
}

func (h *harness) tree(dir string) []string {
	h.tb.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(dir, path)
		out = append(out, relative)
		return err
	})
	if err != nil {
		h.tb.Fatal(err)
	}
	return out
}

func exists(tb testing.TB, path string) bool {
	tb.Helper()
	_, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		tb.Fatal(err)
	}
	return err == nil
}

func (h *harness) remove(id string, files bool) {
	h.tb.Helper()
	if err := h.runtime.Commander().Delete(h.tb.Context(), id, api.DeleteOptions{DeleteFiles: files}); err != nil {
		h.tb.Fatal(err)
	}
}
