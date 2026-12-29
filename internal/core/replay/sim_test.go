package replay_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/qbit"
	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/realdebrid"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/proptest"
)

const (
	simSeeds          = 1000
	simShards         = 10
	simOps            = 7
	simSlots          = 2
	simOutageVariants = 5
	simTickStep       = 30 * time.Second
	simRecoverStep    = 30 * time.Second
	simRecoverLimit   = 30 * time.Minute
	simMaxWaitStep    = 5 * time.Minute
	simUncachedReads  = 1
	simOutageCount    = 1
	simPollInterval   = 30 * time.Second
	simRetryBase      = 30 * time.Second
	simRetryMax       = 2 * time.Minute
	simBackoffBase    = 30 * time.Second
	simBackoffCap     = 2 * time.Minute
	simSubmitTimeout  = 5 * time.Second
	simPollTimeout    = 5 * time.Second
	simOutboxPoll     = 10 * time.Minute
	simPruneInterval  = 24 * time.Hour
	simFailedKeep     = 72 * time.Hour
	simDirPerm        = 0o750
	simFilePerm       = 0o600

	abruptHelperEnv       = "DECYPHARR_ABRUPT_HELPER"
	abruptDirEnv          = "DECYPHARR_ABRUPT_DIR"
	abruptRDEnv           = "DECYPHARR_ABRUPT_RD"
	abruptArrEnv          = "DECYPHARR_ABRUPT_ARR"
	abruptCDNEnv          = "DECYPHARR_ABRUPT_CDN"
	abruptDeadHashEnv     = "DECYPHARR_ABRUPT_DEAD_HASH"
	abruptLiveHashEnv     = "DECYPHARR_ABRUPT_LIVE_HASH"
	abruptDLHashEnv       = "DECYPHARR_ABRUPT_DL_HASH"
	abruptDeadHashSeq     = 9001
	abruptLiveHashSeq     = 9002
	abruptDLHashSeq       = 9003
	abruptPartialPrefix   = "abrupt-partial-prefix-"
	abruptCompleteSuffix  = "abrupt-complete-suffix"
	abruptDownloadPayload = abruptPartialPrefix + abruptCompleteSuffix
	abruptBookRelPath     = "Book.Release/Book.Release.epub"
	abruptWaitTimeout     = 15 * time.Second
	abruptPollTick        = 25 * time.Millisecond
	abruptClockAdvance    = 5 * time.Minute
	abruptChildTimeout    = 30 * time.Second
	abruptFastTiming      = 50 * time.Millisecond
)

type simOpKind uint8

const (
	opSubmitCached simOpKind = iota
	opSubmitUncached
	opSubmitRejected
	opSubmitDead
	opOutage
	opArr500
	opDelete
	opCrashRestart
	opTick
)

func (k simOpKind) String() string {
	switch k {
	case opSubmitCached:
		return "submit_cached"
	case opSubmitUncached:
		return "submit_uncached"
	case opSubmitRejected:
		return "submit_rejected"
	case opSubmitDead:
		return "submit_dead"
	case opOutage:
		return "outage"
	case opArr500:
		return "arr_500"
	case opDelete:
		return "delete"
	case opCrashRestart:
		return "crash_restart"
	case opTick:
		return "tick"
	}
	return "unknown"
}

type simBarrierKind uint8

const (
	barrierNone simBarrierKind = iota
	barrierProviderAdd
	barrierOutboxRunning
	barrierOutputWrite
)

type simOp struct {
	kind    simOpKind
	slot    int
	variant int
}

func (o simOp) String() string { return fmt.Sprintf("%s(%d,%d)", o.kind, o.slot, o.variant) }

func generateSim(seed int64) []simOp {
	rng := rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0x9e3779b97f4a7c15))
	weights := []struct {
		kind   simOpKind
		weight int
	}{
		{opSubmitCached, 15},
		{opSubmitUncached, 15},
		{opSubmitRejected, 9},
		{opSubmitDead, 9},
		{opOutage, 12},
		{opArr500, 8},
		{opDelete, 12},
		{opCrashRestart, 12},
		{opTick, 8},
	}
	total := 0
	for _, w := range weights {
		total += w.weight
	}
	ops := make([]simOp, 0, simOps)
	for range simOps {
		pick := rng.IntN(total)
		chosen := opTick
		for _, w := range weights {
			if pick < w.weight {
				chosen = w.kind
				break
			}
			pick -= w.weight
		}
		ops = append(ops, simOp{
			kind:    chosen,
			slot:    rng.IntN(simSlots),
			variant: rng.IntN(simOutageVariants),
		})
	}
	return ops
}

func simplifySim(o simOp) []simOp {
	var out []simOp
	if o.slot > 0 {
		out = append(out, simOp{kind: o.kind, slot: 0, variant: o.variant})
	}
	if o.variant > 0 {
		out = append(out, simOp{kind: o.kind, slot: o.slot, variant: 0})
	}
	return out
}

// simMetrics aggregates barrier hits and consumed fault counts across all 1,000 seeds.
type simMetrics struct {
	providerAdd   atomic.Int64
	outboxRunning atomic.Int64
	outputWrite   atomic.Int64
	arr500        atomic.Int64

	mu     sync.Mutex
	faults map[string]int
}

func newSimMetrics() *simMetrics {
	return &simMetrics{faults: map[string]int{}}
}

func (m *simMetrics) addFaults(rdFaults map[string]int, arrAnswers int) {
	if arrAnswers > 0 {
		m.arr500.Add(int64(arrAnswers))
	}
	if len(rdFaults) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, n := range rdFaults {
		m.faults[k] += n
	}
}

func (m *simMetrics) verify(t *testing.T) {
	t.Helper()
	if m.providerAdd.Load() == 0 {
		t.Error("coverage: barrierProviderAdd never fired across simulation seeds")
	}
	if m.outboxRunning.Load() == 0 {
		t.Error("coverage: barrierOutboxRunning never fired across simulation seeds")
	}
	if m.outputWrite.Load() == 0 {
		t.Error("coverage: barrierOutputWrite never fired across simulation seeds")
	}
	if m.arr500.Load() == 0 {
		t.Error("coverage: injected Arr 500 fault never fired across simulation seeds")
	}
	requiredFaults := []string{
		fmt.Sprintf("%s:%d", routeInfo, cloudflareDown),
		fmt.Sprintf("%s:%d", routeInfo, http.StatusTooManyRequests),
		fmt.Sprintf("%s:%d", routeSelect, http.StatusTooManyRequests),
		fmt.Sprintf("%s:%d", routeInfo, http.StatusNotFound),
		fmt.Sprintf("%s:%d", routeList, http.StatusInternalServerError),
		fmt.Sprintf("%s:%d", routeAdd, cloudflareDown),
		fmt.Sprintf("%s:%d", routeAdd, http.StatusTooManyRequests),
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, key := range requiredFaults {
		if m.faults[key] == 0 {
			t.Errorf("coverage: injected provider fault %q never fired across simulation seeds", key)
		}
	}
	t.Logf("sim coverage: barriers(provider_add=%d, outbox_running=%d, output_write=%d) arr500=%d rd_faults=%v",
		m.providerAdd.Load(), m.outboxRunning.Load(), m.outputWrite.Load(), m.arr500.Load(), m.faults)
}

// directTransport dispatches HTTP requests straight to in-process handlers with zero sockets or goroutines.
type directTransport struct {
	hosts map[string]http.Handler
}

func (d directTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	handler := d.hosts[req.URL.Host]
	if handler == nil {
		return nil, errRefused
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

// simDownloader writes CDN bytes to the grab partial file and supports pausing mid-write for crash injection.
type simDownloader struct {
	client *http.Client

	mu      sync.Mutex
	held    chan struct{}
	waiting chan struct{}
}

func (d *simDownloader) hold() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.held = make(chan struct{})
	d.waiting = make(chan struct{})
	return d.waiting
}

func (d *simDownloader) release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.held != nil {
		close(d.held)
		d.held = nil
	}
	if d.waiting != nil {
		close(d.waiting)
		d.waiting = nil
	}
}

func (d *simDownloader) takeHold() chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.held == nil {
		return nil
	}
	wait := d.held
	if d.waiting != nil {
		close(d.waiting)
		d.waiting = nil
	}
	return wait
}

func (d *simDownloader) Download(ctx context.Context, req runtime.DownloadRequest, into io.Writer) error {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.Link, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(httpReq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	half := max(1, len(body)/2)
	if _, err = into.Write(body[:half]); err != nil {
		return err
	}
	if wait := d.takeHold(); wait != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
			if err = ctx.Err(); err != nil {
				return err
			}
		}
	}
	_, err = into.Write(body[half:])
	return err
}

func simProfiles(tb testing.TB, arrBaseURL string, action profile.DownloadAction) profile.Registry {
	tb.Helper()
	registry, err := profile.NewRegistry([]profile.Profile{
		{
			Name:             sonarrProfile,
			Category:         tvCategory,
			DownloadAction:   action,
			DownloadUncached: true,
			Arr: &profile.ArrConfig{
				Type: profile.ArrSonarr, Host: arrBaseURL, APIKeyEnv: sonarrKeyEnv, AutoFailBadReleases: true,
			},
		},
		{Name: booksProfile, Category: booksCategory, DownloadAction: profile.ActionDownload},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return registry
}

// simGrab records what the simulation oracle knows about one accepted grab.
type simGrab struct {
	id               string
	hash             string
	name             string
	slot             int
	downloadDir      string
	terminalExpected bool
	deleted          bool
	completedDir     string
	completedFiles   []string
	activePlacement  string
}

type simRunner struct {
	tb          testing.TB
	dir         string
	db          string
	downloads   string
	mount       string
	staging     string
	client      *http.Client
	dl          *simDownloader
	rd          *debrid
	arr         *sonarr
	profiles    profile.Registry
	useDownload bool
	metrics     *simMetrics
	ids         atomic.Int64
	seq         int

	store   *store.Store
	runtime *runtime.Runtime
	qbit    http.Handler
	cancel  context.CancelFunc
	wait    func()

	grabs        []*simGrab
	bySlot       [simSlots]*simGrab
	armedBarrier simBarrierKind
	restarted    bool
	faultsSaved  bool

	mu       sync.Mutex
	problems []string
}

func newSimRunner(tb testing.TB, dir string, useDownload bool, metrics *simMetrics) *simRunner {
	tb.Helper()
	rd, arrSrv := newDebrid(), newSonarr()
	tr := directTransport{hosts: map[string]http.Handler{
		"api.rd.test": rd,
		"cdn.test":    rd,
		"sonarr.test": arrSrv,
	}}
	client := &http.Client{Transport: tr}
	action := profile.ActionSymlink
	if useDownload {
		action = profile.ActionDownload
	}
	return &simRunner{
		tb:          tb,
		dir:         dir,
		db:          filepath.Join(dir, "decypharr.db"),
		downloads:   filepath.Join(dir, "downloads"),
		mount:       filepath.Join(dir, "mount", "__all__"),
		staging:     filepath.Join(dir, "staging"),
		client:      client,
		dl:          &simDownloader{client: client},
		rd:          rd,
		arr:         arrSrv,
		profiles:    simProfiles(tb, arrURL, action),
		useDownload: useDownload,
		metrics:     metrics,
	}
}

func (r *simRunner) failf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.problems = append(r.problems, fmt.Sprintf(format, args...))
}

func (r *simRunner) hasProblems() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.problems) > 0
}

func (r *simRunner) snapshotProblems() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.problems)
}

func (r *simRunner) recordFaults() {
	if r.faultsSaved || r.metrics == nil {
		return
	}
	r.faultsSaved = true
	r.metrics.addFaults(r.rd.consumedFaults(), r.arr.consumedAnswers())
}

func (r *simRunner) newID() string { return "sim-" + strconv.FormatInt(r.ids.Add(1), 10) }

func (r *simRunner) start() {
	r.tb.Helper()
	held, err := store.Open(r.tb.Context(), r.db)
	if err != nil {
		r.failf("open SQLite store: %v", err)
		return
	}
	rdClient, err := realdebrid.New(provider.Config{
		Name: rdName, AccountID: rdAccount, APIKey: rdKey, BaseURL: rdBase, HTTP: r.client,
	})
	if err != nil {
		r.tb.Fatal(err)
	}
	arrClient, err := arr.NewClient(arr.Config{
		Name: sonarrProfile, Type: profile.ArrSonarr, Host: arrURL, APIKey: arrKey, HTTP: r.client,
		Logger: zerolog.Nop(),
	})
	if err != nil {
		r.tb.Fatal(err)
	}
	prober, err := runtime.NewProber(runtime.ProberConfig{Providers: []provider.Client{rdClient}})
	if err != nil {
		r.tb.Fatal(err)
	}
	built, err := runtime.New(runtime.Config{
		Store: held, Profiles: r.profiles, DownloadRoot: r.downloads, MountRoot: r.mount,
		Stager: api.NewFileStager(r.staging), Providers: []provider.Client{rdClient},
		Arrs: map[string]outbox.ArrClient{sonarrProfile: arrClient},
		StreamURL: func(itemID string, file store.LibraryFile) string {
			return "http://decypharr.test/strm/" + itemID + "/" + file.ID
		},
		LinkDownloader: r.dl,
		Prober:         prober,
		Outbox: runtime.OutboxConfig{
			PollInterval: simOutboxPoll,
			Backoff:      outbox.Backoff{Base: simBackoffBase, Cap: simBackoffCap},
		},
		Timing: runtime.Timing{
			Poll: simPollInterval, RetryBase: simRetryBase, RetryMax: simRetryMax,
			ReapBase: simRetryBase, ReapMax: simRetryMax,
			SubmitTimeout: simSubmitTimeout, SubmitGrace: simSubmitTimeout,
			PollTimeout: simPollTimeout, Housekeeping: time.Hour,
			PruneInterval: simPruneInterval, FailedRetention: simFailedKeep,
		},
		NewID: r.newID, Logger: zerolog.Nop(), CommandLogger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		_ = held.Close()
		r.failf("build runtime: %v", err)
		return
	}
	r.store, r.runtime = held, built
	r.serveQbit()
	ctx, cancel := context.WithCancel(r.tb.Context())
	var wg sync.WaitGroup
	wg.Go(func() {
		if runErr := built.Run(ctx); runErr != nil {
			r.failf("runtime Run error: %v", runErr)
		}
	})
	r.cancel = cancel
	r.wait = wg.Wait
}

func (r *simRunner) serveQbit() {
	r.tb.Helper()
	keys := func(name string) string {
		if name == sonarrKeyEnv {
			return arrKey
		}
		return ""
	}
	gate, err := api.NewGate(api.StaticVerifier{Username: apiUser, Password: apiPassword, Token: apiToken},
		r.profiles, keys)
	if err != nil {
		r.tb.Fatal(err)
	}
	sessions, err := api.NewSessions([]byte("sim-sessions"), 0, nil)
	if err != nil {
		r.tb.Fatal(err)
	}
	r.qbit, err = qbit.New(qbit.Config{
		Reader: r.store, Commander: r.runtime.Commander(), Profiles: r.profiles, Gate: gate,
		Sessions: sessions, DownloadRoot: r.downloads, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		r.tb.Fatal(err)
	}
}

func (r *simRunner) stop() {
	r.stopWith(nil)
}

func (r *simRunner) stopWith(afterWait func()) {
	if r.cancel == nil {
		return
	}
	r.cancel()
	r.wait()
	r.cancel, r.wait = nil, nil
	if afterWait != nil {
		afterWait()
	}
	if err := r.store.Close(); err != nil {
		r.failf("close SQLite store: %v", err)
	}
	r.store, r.runtime, r.qbit = nil, nil, nil
}

func (r *simRunner) crashRestart(afterWait func()) {
	r.restarted = true
	r.stopWith(afterWait)
	r.start()
	synctest.Wait()
}

func (r *simRunner) qbitCall(method, target string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(r.tb.Context(), method, "/api/v2/"+target, body)
	req.Header.Set("Authorization", "Bearer "+apiToken)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	r.qbit.ServeHTTP(rec, req)
	return rec
}

func (r *simRunner) slotReleaseName(_ int) string {
	// Both slots share the exact same release name to stress concurrent same-name isolation.
	return showName
}

func (r *simRunner) apply(o simOp) {
	switch o.kind {
	case opSubmitCached:
		r.submitSlot(o.slot, release{}, false)
	case opSubmitUncached:
		r.submitSlot(o.slot, release{uncached: simUncachedReads}, false)
	case opSubmitRejected:
		r.submitSlot(o.slot, release{reject: true}, true)
	case opSubmitDead:
		r.submitSlot(o.slot, release{dead: true}, true)
	case opOutage:
		r.injectOutage(o.variant)
	case opArr500:
		r.arr.answer(http.StatusInternalServerError, http.StatusInternalServerError)
	case opDelete:
		r.deleteSlot(o.slot)
	case opCrashRestart:
		r.applyCrashRestart(o.variant)
	case opTick:
		if len(r.grabs) == 0 {
			return
		}
		<-time.After(simTickStep)
		synctest.Wait()
	}
}

func (r *simRunner) applyCrashRestart(variant int) {
	switch variant {
	case 1:
		r.armedBarrier = barrierProviderAdd
	case 2:
		r.armedBarrier = barrierOutboxRunning
	case 3:
		if r.useDownload {
			r.armedBarrier = barrierOutputWrite
			return
		}
		r.armedBarrier = barrierProviderAdd
	default:
		if len(r.grabs) == 0 {
			return
		}
		r.crashRestart(nil)
	}
}

func (r *simRunner) armForSubmit(plan release, terminal bool) (simBarrierKind, <-chan struct{}) {
	switch r.armedBarrier {
	case barrierProviderAdd:
		if !terminal {
			r.armedBarrier = barrierNone
			return barrierProviderAdd, r.rd.holdAdd()
		}
	case barrierOutboxRunning:
		if terminal {
			r.armedBarrier = barrierNone
			return barrierOutboxRunning, r.arr.hold(failedRoute)
		}
	case barrierOutputWrite:
		if !terminal && r.useDownload && plan.uncached == 0 {
			r.armedBarrier = barrierNone
			return barrierOutputWrite, r.dl.hold()
		}
	case barrierNone:
	}
	return barrierNone, nil
}

func (r *simRunner) submitSlot(slot int, plan release, terminal bool) {
	if current := r.bySlot[slot]; current != nil && !current.deleted {
		return
	}
	r.seq++
	hash := infohash(r.seq)
	name := r.slotReleaseName(slot)
	r.rd.script(hash, plan)
	r.arr.grabbed(hash)
	barrier, waitCh := r.armForSubmit(plan, terminal)
	form := url.Values{"urls": {magnet(hash, name)}, "category": {tvCategory}}
	rec := r.qbitCall(http.MethodPost, "torrents/add", strings.NewReader(form.Encode()),
		"application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK {
		r.releaseBarrier(barrier)
		r.failf("qbit add %s returned %d: %s", hash, rec.Code, rec.Body)
		return
	}
	held, err := r.store.FindGrabsByLookupKey(r.tb.Context(), hash)
	if err != nil || len(held) != 1 {
		r.releaseBarrier(barrier)
		r.failf("admission invariant: accepted %s found %d SQLite rows (err=%v), want 1", hash, len(held), err)
		return
	}
	g := &simGrab{
		id:               held[0].State.ID,
		hash:             hash,
		name:             name,
		slot:             slot,
		downloadDir:      held[0].State.Admission.DownloadDir,
		terminalExpected: terminal,
	}
	r.grabs = append(r.grabs, g)
	r.bySlot[slot] = g
	synctest.Wait()
	if barrier != barrierNone {
		r.handleBarrier(barrier, waitCh)
	}
}

func (r *simRunner) releaseBarrier(barrier simBarrierKind) {
	switch barrier {
	case barrierProviderAdd:
		r.rd.releaseAdd()
	case barrierOutboxRunning:
		r.arr.release()
	case barrierOutputWrite:
		r.dl.release()
	case barrierNone:
	}
}

func (r *simRunner) waitForBarrier(barrier simBarrierKind, waitCh <-chan struct{}) bool {
	if barrier == barrierProviderAdd {
		select {
		case <-waitCh:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(simPollInterval + time.Second)
	defer timer.Stop()
	select {
	case <-waitCh:
		synctest.Wait()
		return true
	case <-timer.C:
		synctest.Wait()
		return false
	}
}

func (r *simRunner) handleBarrier(barrier simBarrierKind, waitCh <-chan struct{}) {
	if !r.waitForBarrier(barrier, waitCh) {
		r.releaseBarrier(barrier)
		return
	}
	switch barrier {
	case barrierProviderAdd:
		r.verifyProviderAddInterrupted()
		if r.metrics != nil {
			r.metrics.providerAdd.Add(1)
		}
		r.crashRestart(r.rd.releaseAdd)
	case barrierOutboxRunning:
		r.verifyOutboxRunningInterrupted()
		if r.metrics != nil {
			r.metrics.outboxRunning.Add(1)
		}
		r.crashRestart(r.arr.release)
	case barrierOutputWrite:
		r.verifyOutputWriteInterrupted()
		if r.metrics != nil {
			r.metrics.outputWrite.Add(1)
		}
		r.crashRestart(r.dl.release)
	case barrierNone:
	}
}

func (r *simRunner) verifyProviderAddInterrupted() {
	byID, err := r.grabsByID()
	if err != nil {
		r.failf("provider_add barrier: list grabs: %v", err)
		return
	}
	guards, err := r.store.ListIntents(r.tb.Context(), store.OutboxFilter{
		Kinds: []grab.IntentKind{grab.IntentProviderDelete},
	})
	if err != nil {
		r.failf("provider_add barrier: list provider_delete intents: %v", err)
		return
	}
	for _, g := range r.grabs {
		if g.deleted {
			continue
		}
		held, found := byID[g.id]
		if !found || held.State.Phase != grab.PhaseSubmitting {
			continue
		}
		hasGuard := slices.ContainsFunc(guards, func(i store.OutboxIntent) bool {
			return i.Intent.GrabID == g.id && i.Intent.InfoHash != "" && i.State == store.IntentPending
		})
		if hasGuard && slices.ContainsFunc(r.rd.idsOf(g.hash), r.rd.live) {
			return
		}
	}
	r.failf("provider_add barrier: no submitting grab has both a pending BeginAdd guard and a live RD torrent")
}

func (r *simRunner) verifyOutboxRunningInterrupted() {
	running, err := r.store.ListIntents(r.tb.Context(), store.OutboxFilter{
		Kinds:  []grab.IntentKind{grab.IntentArrFail},
		States: []store.IntentState{store.IntentRunning},
	})
	if err != nil || len(running) == 0 {
		r.failf("outbox_running barrier: no running arr_fail intent persisted (err=%v)", err)
		return
	}
	recorded := slices.ContainsFunc(running, func(i store.OutboxIntent) bool {
		return r.arr.failed(i.Intent.DownloadID) == 1
	})
	if !recorded {
		r.failf(
			"outbox_running barrier: running arr_fail intent(s) %+v have no recorded Arr failure before reply",
			running,
		)
	}
}

func (r *simRunner) verifyOutputWriteInterrupted() {
	byID, err := r.grabsByID()
	if err != nil {
		r.failf("output_write barrier: list grabs: %v", err)
		return
	}
	for _, g := range r.grabs {
		if g.deleted {
			continue
		}
		held, found := byID[g.id]
		if !found || held.State.Phase != grab.PhaseActing {
			continue
		}
		if hasNonEmptyPartial(g.downloadDir) {
			return
		}
	}
	r.failf("output_write barrier: no acting grab has a non-empty .decypharr-*.partial file on disk")
}

func hasNonEmptyPartial(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".decypharr-") || !strings.HasSuffix(entry.Name(), ".partial") {
			continue
		}
		if info, infoErr := entry.Info(); infoErr == nil && info.Size() > 0 {
			return true
		}
	}
	return false
}

func (r *simRunner) injectOutage(variant int) {
	switch variant {
	case 0:
		r.rd.fail(routeInfo, cloudflareDown, simOutageCount)
	case 1:
		r.rd.fail(routeInfo, http.StatusTooManyRequests, simOutageCount)
		r.rd.fail(routeSelect, http.StatusTooManyRequests, 1)
	case 2:
		r.rd.fail(routeInfo, http.StatusNotFound, simOutageCount)
		r.rd.fail(routeList, http.StatusInternalServerError, 1)
	case 3:
		r.rd.fail(routeAdd, cloudflareDown, 1)
	case 4:
		r.rd.fail(routeAdd, http.StatusTooManyRequests, 1)
	}
}

func (r *simRunner) grabsByID() (map[string]store.GrabSnapshot, error) {
	list, err := r.store.ListGrabs(r.tb.Context(), store.GrabFilter{})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.GrabSnapshot, len(list))
	for _, g := range list {
		byID[g.State.ID] = g
	}
	return byID, nil
}

func (r *simRunner) snapshotCompleted(byID map[string]store.GrabSnapshot) {
	for _, g := range r.grabs {
		if g.deleted {
			continue
		}
		held, found := byID[g.id]
		if !found {
			continue
		}
		if held.State.Active.Named() {
			g.activePlacement = held.State.Active.ProviderTorrentID()
		}
		if held.State.Phase == grab.PhaseComplete && g.completedDir == "" {
			g.completedDir = held.State.Admission.DownloadDir
			g.completedFiles = files(r.tb, g.completedDir)
		}
	}
}

func (r *simRunner) hasOtherLiveGrab(excludeID string) bool {
	for _, g := range r.grabs {
		if !g.deleted && g.id != excludeID {
			return true
		}
	}
	return false
}

func (r *simRunner) deleteSlot(slot int) {
	target := r.bySlot[slot]
	if target == nil || target.deleted {
		return
	}
	hasOthers := r.hasOtherLiveGrab(target.id)
	if hasOthers {
		byID, err := r.grabsByID()
		if err != nil {
			r.failf("pre-delete snapshot list grabs: %v", err)
		} else {
			r.snapshotCompleted(byID)
		}
	}
	form := url.Values{"hashes": {target.hash}, "deleteFiles": {"true"}}
	rec := r.qbitCall(http.MethodPost, "torrents/delete", strings.NewReader(form.Encode()),
		"application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK {
		r.failf("qbit delete %s returned %d: %s", target.hash, rec.Code, rec.Body)
		return
	}
	target.deleted = true
	r.bySlot[slot] = nil
	synctest.Wait()
	if hasOthers {
		r.checkNoCrossGrabDelete(target)
	}
}

func (r *simRunner) checkNoCrossGrabDelete(deleted *simGrab) {
	byID, err := r.grabsByID()
	if err != nil {
		r.failf("cross-grab check list grabs: %v", err)
		return
	}
	for _, other := range r.grabs {
		if other.deleted || other.id == deleted.id {
			continue
		}
		held, found := byID[other.id]
		if !found {
			r.failf("cross-grab delete: deleting %s removed grab %s", deleted.id, other.id)
			continue
		}
		r.checkSurvivingGrab(deleted.id, other, held)
	}
}

func (r *simRunner) checkSurvivingGrab(deletedID string, other *simGrab, held store.GrabSnapshot) {
	if other.completedDir != "" {
		if held.State.Phase != grab.PhaseComplete {
			r.failf("cross-grab delete: deleting %s changed complete grab %s to %s",
				deletedID, other.id, held.State.Phase)
		}
		if _, statErr := os.Lstat(other.completedDir); statErr != nil {
			r.failf("cross-grab delete: deleting %s removed dir %s of grab %s: %v",
				deletedID, other.completedDir, other.id, statErr)
		} else if after := files(r.tb, other.completedDir); !slices.Equal(after, other.completedFiles) {
			r.failf("cross-grab delete: deleting %s altered files of %s from %q to %q",
				deletedID, other.id, other.completedFiles, after)
		}
	}
	if other.activePlacement != "" && !other.terminalExpected && !r.rd.live(other.activePlacement) {
		r.failf("cross-grab delete: deleting %s deleted RD placement %s of grab %s",
			deletedID, other.activePlacement, other.id)
	}
}

func (r *simRunner) checkStep(o simOp) {
	if len(r.grabs) == 0 {
		return
	}
	for _, g := range r.grabs {
		if !g.deleted && !g.terminalExpected && r.arr.failed(g.hash) > 0 {
			r.failf("unconfirmed blocklist: healthy grab %s (%s) was failed in Arr", g.id, g.hash)
		}
	}
	if o.kind != opCrashRestart || r.armedBarrier != barrierNone {
		return
	}
	byID, err := r.grabsByID()
	if err != nil {
		r.failf("list grabs after restart: %v", err)
		return
	}
	for _, g := range r.grabs {
		if !g.deleted {
			if _, found := byID[g.id]; !found {
				r.failf("ghost grab: non-deleted grab %s vanished across crash restart", g.id)
			}
		}
	}
}

func (r *simRunner) settle() {
	r.rd.heal()
	deadline := time.Now().Add(simRecoverLimit)
	for {
		synctest.Wait()
		if r.quiescent() {
			return
		}
		if !time.Now().Before(deadline) {
			r.failf("simulation did not reach quiescence within %s", simRecoverLimit)
			return
		}
		r.advanceTowardNextWork(deadline)
	}
}

func (r *simRunner) advanceTowardNextWork(deadline time.Time) {
	wait := simRecoverStep
	if due, ok, err := r.store.NextIntentDueAt(r.tb.Context()); err == nil && ok {
		if delta := time.Until(due) + time.Second; delta > wait {
			wait = min(delta, simMaxWaitStep)
		}
	}
	if left := time.Until(deadline); left < wait {
		wait = max(left, time.Millisecond)
	}
	<-time.After(wait)
}

func (r *simRunner) quiescent() bool {
	if len(r.grabs) == 0 {
		return true
	}
	byID, err := r.grabsByID()
	if err != nil {
		return false
	}
	for _, g := range r.grabs {
		held, found := byID[g.id]
		if g.deleted {
			if found {
				return false
			}
			continue
		}
		if !found {
			return true
		}
		if held.State.Phase != grab.PhaseComplete && held.State.Phase != grab.PhaseFailed {
			return false
		}
	}
	intents, err := r.store.ListIntents(r.tb.Context(), store.OutboxFilter{
		States: []store.IntentState{store.IntentPending, store.IntentRunning},
	})
	return err == nil && len(intents) == 0
}

func (r *simRunner) verifyFinal() {
	if len(r.grabs) == 0 {
		return
	}
	// Ensure every active seed exercises at least one SQLite WAL close+reopen on disk.
	if !r.restarted {
		r.stop()
		held, err := store.Open(r.tb.Context(), r.db)
		if err != nil {
			r.failf("reopen SQLite store: %v", err)
			return
		}
		r.store = held
		defer func() {
			if closeErr := held.Close(); closeErr != nil {
				r.failf("close reopened SQLite store: %v", closeErr)
			}
			r.store = nil
		}()
	}
	if r.hasProblems() {
		return
	}
	ctx := r.tb.Context()
	grabs, err := r.store.ListGrabs(ctx, store.GrabFilter{})
	if err != nil {
		r.failf("list grabs after recovery: %v", err)
		return
	}
	items, err := r.store.ListLibraryItems(ctx)
	if err != nil {
		r.failf("list library items after recovery: %v", err)
		return
	}
	intents, err := r.store.ListIntents(ctx, store.OutboxFilter{})
	if err != nil {
		r.failf("list outbox intents after recovery: %v", err)
		return
	}
	admitted := r.verifyGrabsAndArr(grabs, items, intents)
	r.verifySQLiteInvariants(grabs, items, intents, admitted)
}

func (r *simRunner) verifyGrabsAndArr(
	grabs []store.GrabSnapshot, items []store.LibraryItemSnapshot, intents []store.OutboxIntent,
) map[string]*simGrab {
	admitted := make(map[string]*simGrab, len(r.grabs))
	admittedHealthy := map[string]*simGrab{}
	expectedLive := 0
	for _, g := range r.grabs {
		admitted[g.id] = g
		if !g.deleted {
			expectedLive++
		}
		if !g.terminalExpected {
			admittedHealthy[strings.ToLower(g.hash)] = g
		}
	}
	byID := make(map[string]store.GrabSnapshot, len(grabs))
	for _, g := range grabs {
		if _, dup := byID[g.State.ID]; dup {
			r.failf("duplicate grab row in SQLite: %s", g.State.ID)
		}
		if _, known := admitted[g.State.ID]; !known {
			r.failf("unexpected extra grab row in SQLite: %s (hash=%s, phase=%s)",
				g.State.ID, g.State.LookupKey, g.State.Phase)
		}
		byID[g.State.ID] = g
	}
	if len(grabs) != expectedLive {
		r.failf("SQLite grab row count = %d, want %d live admitted grabs", len(grabs), expectedLive)
	}
	itemsByID := r.verifyLibraryOwnership(items, admittedHealthy)
	deletedIDs := r.rd.deleted()
	expectedDirs := map[string]bool{}
	for _, g := range r.grabs {
		held, found := byID[g.id]
		switch {
		case g.deleted:
			r.verifyDeletedGrab(g, held, found)
		case !found:
			r.failf("ghost grab: accepted non-deleted grab %s has no DB row after recovery", g.id)
		case g.terminalExpected:
			r.verifyTerminalGrab(g, held, intents)
		default:
			expectedDirs[filepath.Clean(held.State.Admission.DownloadDir)] = true
			r.verifyHealthyGrab(g, held, itemsByID, deletedIDs)
		}
	}
	r.verifyDownloadTree(expectedDirs)
	return admitted
}

func (r *simRunner) verifyLibraryOwnership(
	items []store.LibraryItemSnapshot, admittedHealthy map[string]*simGrab,
) map[string]store.LibraryItemSnapshot {
	itemsByID := make(map[string]store.LibraryItemSnapshot, len(items))
	for _, item := range items {
		key := strings.ToLower(item.ID)
		if _, dup := itemsByID[key]; dup {
			r.failf("duplicate library item row in SQLite: %s", item.ID)
		}
		if _, allowed := admittedHealthy[key]; !allowed {
			r.failf("unexpected extra library item in SQLite: %s (bad=%t, files=%d)",
				item.ID, item.Bad, len(item.Files))
		}
		for _, p := range item.Placements {
			if gotHash := r.rd.hashOf(p.Key.ProviderTorrentID); gotHash != key {
				r.failf("library item %s references RD placement %s with wrong infohash %q",
					item.ID, p.Key.ProviderTorrentID, gotHash)
			}
		}
		itemsByID[key] = item
	}
	return itemsByID
}

func (r *simRunner) verifyDownloadTree(expectedDirs map[string]bool) {
	root := filepath.Clean(r.downloads)
	if _, err := os.Lstat(root); os.IsNotExist(err) {
		if len(expectedDirs) > 0 {
			r.failf("downloads root %s missing with %d expected grab dirs", root, len(expectedDirs))
		}
		return
	}
	categoryDir := filepath.Join(root, tvCategory)
	seenExpected := map[string]bool{}
	walkErr := filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			r.failf("walk downloads root at %s: %v", p, err)
			return nil
		}
		return r.checkDownloadPath(root, categoryDir, p, entry, expectedDirs, seenExpected)
	})
	if walkErr != nil {
		r.failf("walk downloads root %s: %v", root, walkErr)
	}
	for dir := range expectedDirs {
		if !seenExpected[dir] {
			r.failf("expected grab output dir missing under downloads root: %s", dir)
		}
	}
}

func (r *simRunner) checkDownloadPath(
	root, categoryDir, p string, entry fs.DirEntry, expectedDirs, seenExpected map[string]bool,
) error {
	clean := filepath.Clean(p)
	if clean == root || (entry.IsDir() && clean == categoryDir) {
		return nil
	}
	if expectedDirs[clean] {
		seenExpected[clean] = true
		return nil
	}
	if ownedByAnyDir(clean, expectedDirs) {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".partial") {
			r.failf("leftover partial file under downloads root: %s", clean)
		}
		return nil
	}
	r.failf("unexpected leftover path under downloads root: %s", clean)
	if entry.IsDir() {
		return filepath.SkipDir
	}
	return nil
}

func ownedByAnyDir(path string, dirs map[string]bool) bool {
	for dir := range dirs {
		if strings.HasPrefix(path, dir+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (r *simRunner) verifyDeletedGrab(g *simGrab, held store.GrabSnapshot, found bool) {
	if found {
		r.failf("deleted grab %s still exists in phase %s", g.id, held.State.Phase)
	}
	if g.downloadDir != "" {
		if _, err := os.Lstat(g.downloadDir); !os.IsNotExist(err) {
			r.failf("deleted grab %s output dir %s still exists on disk (err=%v)", g.id, g.downloadDir, err)
		}
	}
	if !g.terminalExpected && r.arr.failed(g.hash) > 0 {
		r.failf("unconfirmed blocklist: deleted healthy grab %s failed in Arr", g.id)
	}
	if r.arr.failed(g.hash) > 1 {
		r.failf("duplicate Arr fail: deleted grab %s failed %d times", g.id, r.arr.failed(g.hash))
	}
}

func (r *simRunner) verifyTerminalGrab(g *simGrab, held store.GrabSnapshot, intents []store.OutboxIntent) {
	if held.State.Phase != grab.PhaseFailed {
		r.failf("terminal grab %s ended in %s, want failed", g.id, held.State.Phase)
	}
	if got := r.arr.failed(g.hash); got != 1 {
		r.failf("unheard or duplicate Arr fail: grab %s (%s) reported %d times, want 1", g.id, g.hash, got)
	}
	done := slices.ContainsFunc(intents, func(i store.OutboxIntent) bool {
		return i.Intent.Kind == grab.IntentArrFail && i.Intent.GrabID == g.id && i.State == store.IntentDone
	})
	if !done {
		r.failf("unheard Arr fail: grab %s has no done arr_fail intent", g.id)
	}
}

func (r *simRunner) verifyHealthyGrab(
	g *simGrab, held store.GrabSnapshot, itemsByID map[string]store.LibraryItemSnapshot, deletedIDs []string,
) {
	if held.State.Phase != grab.PhaseComplete {
		r.failf("healthy grab %s ended in %s (%s), want complete",
			g.id, held.State.Phase, held.State.FailureReason)
	}
	if got := r.arr.failed(g.hash); got != 0 {
		r.failf("unconfirmed blocklist: healthy grab %s (%s) reported %d fails to Arr", g.id, g.hash, got)
	}
	wantHash := strings.ToLower(g.hash)
	if !held.State.Active.Named() {
		r.failf("healthy complete grab %s has no active placement", g.id)
	} else {
		pid := held.State.Active.ProviderTorrentID()
		if !r.rd.live(pid) || slices.Contains(deletedIDs, pid) {
			r.failf("unconfirmed provider delete: healthy grab %s placement %s was deleted", g.id, pid)
		}
		if gotHash := r.rd.hashOf(pid); gotHash != wantHash {
			r.failf("placement infohash mismatch: grab %s (%s) points at RD torrent %s (%s)",
				g.id, wantHash, pid, gotHash)
		}
	}
	item, found := itemsByID[wantHash]
	if !found || item.Bad || len(item.Files) == 0 {
		r.failf("healthy complete grab %s missing library item (found=%t, bad=%t, files=%d)",
			g.id, found, item.Bad, len(item.Files))
	}
	dir := held.State.Admission.DownloadDir
	written := files(r.tb, dir)
	if len(written) == 0 {
		r.failf("cross-grab delete or missing output: grab %s dir %s is empty", g.id, dir)
		return
	}
	for _, rel := range written {
		if strings.HasSuffix(rel, ".partial") {
			r.failf("leftover partial output file in grab %s dir %s: %s", g.id, dir, rel)
		}
	}
}

func (r *simRunner) collectOwnerHashes(
	grabs []store.GrabSnapshot, items []store.LibraryItemSnapshot,
) map[string]string {
	ownerHash := map[string]string{}
	for _, g := range grabs {
		if g.State.Active.Named() {
			ownerHash[g.State.Active.ProviderTorrentID()] = strings.ToLower(g.State.LookupKey)
		}
	}
	for _, item := range items {
		want := strings.ToLower(item.ID)
		for _, p := range item.Placements {
			pid := p.Key.ProviderTorrentID
			if prev, exists := ownerHash[pid]; exists && prev != want {
				r.failf("RD placement %s claimed by conflicting infohashes %q and %q", pid, prev, want)
			}
			ownerHash[pid] = want
		}
	}
	return ownerHash
}

func (r *simRunner) verifySQLiteInvariants(
	grabs []store.GrabSnapshot,
	items []store.LibraryItemSnapshot,
	intents []store.OutboxIntent,
	admitted map[string]*simGrab,
) {
	ctx := r.tb.Context()
	refCounts := r.collectPlacementRefs(grabs, items)
	ownerHash := r.collectOwnerHashes(grabs, items)
	for _, pid := range r.rd.liveIDs() {
		if refCounts[pid] == 0 {
			r.failf("orphaned provider torrent: RD placement %s is live with 0 SQLite references", pid)
		}
		if gotHash := r.rd.hashOf(pid); gotHash == "" || gotHash != ownerHash[pid] {
			r.failf("live RD torrent %s has infohash %q, want SQLite owner hash %q", pid, gotHash, ownerHash[pid])
		}
	}
	for pid, want := range refCounts {
		got, countErr := r.store.PlacementReferenceCount(ctx, rdName, rdAccount, pid)
		if countErr != nil || got != want {
			r.failf("SQLite invariant: placement %s refcount=%d (err=%v), want %d", pid, got, countErr, want)
		}
		if want > 0 && !r.rd.live(pid) {
			r.failf("dangling SQLite placement: %s has %d references but is absent on RD", pid, want)
		}
	}
	for _, intent := range intents {
		r.verifyOutboxDisposition(intent, refCounts, admitted)
	}
}

func (r *simRunner) verifyOutboxDisposition(
	intent store.OutboxIntent, refCounts map[string]int, admitted map[string]*simGrab,
) {
	switch intent.State {
	case store.IntentDone:
		return
	case store.IntentCancelled:
		switch intent.Intent.Kind {
		case grab.IntentProviderDelete:
			pid := intent.Intent.Target().ProviderTorrentID
			if intent.Intent.InfoHash != "" || refCounts[pid] == 0 {
				r.failf(
					"spurious cancel of provider_delete intent %d (pid=%q, infohash=%q, refs=%d, live=%t, reason=%q)",
					intent.ID,
					pid,
					intent.Intent.InfoHash,
					refCounts[pid],
					r.rd.live(pid),
					intent.LastError,
				)
			}
		case grab.IntentArrFail:
			g := admitted[intent.Intent.GrabID]
			if g == nil || !g.deleted {
				r.failf("spurious cancel of arr_fail intent %d for non-deleted grab %s (reason=%q)",
					intent.ID, intent.Intent.GrabID, intent.LastError)
			}
		case grab.IntentDirCleanup, grab.IntentArrReacquire:
			r.failf("spurious cancel of %s intent %d (reason=%q)", intent.Intent.Kind, intent.ID, intent.LastError)
		}
	case store.IntentPending, store.IntentRunning, store.IntentDead:
		r.failf("SQLite invariant: unsettled outbox intent remains: %+v", intent)
	}
}

func (r *simRunner) collectPlacementRefs(
	grabs []store.GrabSnapshot, items []store.LibraryItemSnapshot,
) map[string]int {
	refCounts := map[string]int{}
	r.addGrabPlacementRefs(grabs, refCounts)
	r.addLibraryPlacementRefs(items, refCounts)
	for _, g := range r.grabs {
		for _, id := range r.rd.idsOf(g.hash) {
			if _, seen := refCounts[id]; !seen {
				refCounts[id] = 0
			}
		}
	}
	return refCounts
}

func (r *simRunner) addGrabPlacementRefs(grabs []store.GrabSnapshot, refCounts map[string]int) {
	for _, g := range grabs {
		for _, p := range g.Placements {
			if !provider.Named(p.Ref.ProviderTorrentID()) {
				r.failf("SQLite invariant: grab %s holds unnamed placement %+v", g.State.ID, p)
			}
		}
		if g.State.Active.Named() {
			refCounts[g.State.Active.ProviderTorrentID()]++
		}
	}
}

func (r *simRunner) addLibraryPlacementRefs(items []store.LibraryItemSnapshot, refCounts map[string]int) {
	for _, item := range items {
		if len(item.Files) == 0 {
			r.failf("SQLite invariant: library item %s has no files", item.ID)
		}
		for _, p := range item.Placements {
			if !provider.Named(p.Key.ProviderTorrentID) {
				r.failf("SQLite invariant: library item %s holds unnamed placement %+v", item.ID, p)
			}
			refCounts[p.Key.ProviderTorrentID]++
		}
	}
}

func buildTemplateDB(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "template.db")
	held, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatalf("open template SQLite store: %v", err)
	}
	if closeErr := held.Close(); closeErr != nil {
		t.Fatalf("close template SQLite store: %v", closeErr)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read template SQLite store: %v", err)
	}
	return raw
}

func runSim(
	t *testing.T, shardDir string, templateDB []byte, runSeq int, ops []simOp, metrics *simMetrics,
) []string {
	t.Helper()
	seedDir := filepath.Join(shardDir, "run-"+strconv.Itoa(runSeq))
	if err := os.MkdirAll(seedDir, simDirPerm); err != nil {
		return []string{fmt.Sprintf("mkdir seed dir: %v", err)}
	}
	defer func() { _ = os.RemoveAll(seedDir) }()
	if err := os.WriteFile(filepath.Join(seedDir, "decypharr.db"), templateDB, simFilePerm); err != nil {
		return []string{fmt.Sprintf("seed template SQLite db: %v", err)}
	}
	useDownload := len(ops) > 0 && ops[0].variant%2 == 0

	var problems []string
	synctest.Test(t, func(t *testing.T) {
		r := newSimRunner(t, seedDir, useDownload, metrics)
		stepPrefix := ""
		defer func() {
			r.stop()
			r.recordFaults()
			if got := r.snapshotProblems(); len(got) > 0 {
				if stepPrefix != "" {
					problems = append([]string{stepPrefix}, got...)
				} else {
					problems = got
				}
			}
		}()
		r.start()
		synctest.Wait()
		for i, o := range ops {
			r.apply(o)
			r.checkStep(o)
			if r.hasProblems() {
				stepPrefix = fmt.Sprintf("after step %d (%v):", i+1, o)
				return
			}
		}
		r.settle()
		if !r.hasProblems() {
			r.verifyFinal()
		}
	})
	return problems
}

func TestCrashRecoverySimulation(t *testing.T) {
	t.Parallel()
	templateDB := buildTemplateDB(t)
	metrics := newSimMetrics()
	t.Cleanup(func() {
		metrics.verify(t)
	})
	for shard := range int64(simShards) {
		t.Run(fmt.Sprintf("shard %d", shard), func(t *testing.T) {
			t.Parallel()
			shardDir := t.TempDir()
			runSeq := 0
			proptest.CheckWhy(t, proptest.Config{Seeds: simSeeds / simShards}, func(seed int64) []simOp {
				return generateSim(seed*simShards - shard)
			}, func(ops []simOp) []string {
				runSeq++
				return runSim(t, shardDir, templateDB, runSeq, ops, metrics)
			}, simplifySim)
		})
	}
}

type abruptStack struct {
	store   *store.Store
	runtime *runtime.Runtime
	qbit    http.Handler
	stop    func()
}

type abruptEndpoints struct {
	dir        string
	rdBaseURL  string
	arrBaseURL string
	cdnBaseURL string
}

type abruptHashes struct {
	dead     string
	live     string
	download string
}

type abruptWALState struct {
	deadID             string
	liveID             string
	dlID               string
	abandonedArrFailID int64
	beginAddGuardID    int64
}

type abruptCDNDownloader struct {
	client  *http.Client
	baseURL string
}

func (d abruptCDNDownloader) Download(ctx context.Context, req runtime.DownloadRequest, into io.Writer) error {
	parsed, err := url.Parse(req.Link)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+parsed.RequestURI(), http.NoBody)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(httpReq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("abrupt CDN download status %d", resp.StatusCode)
	}
	_, err = io.Copy(into, resp.Body)
	return err
}

func startAbruptCDN(t *testing.T) (string, func()) {
	t.Helper()
	hold := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(hold) })
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(abruptPartialPrefix))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-hold:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = w.Write([]byte(abruptDownloadPayload))
	}))
	t.Cleanup(func() {
		release()
		srv.Close()
	})
	return srv.URL, release
}

func startAbruptStack(
	t *testing.T, ep abruptEndpoints, now func() time.Time, submitTimeout time.Duration,
) *abruptStack {
	t.Helper()
	dbPath := filepath.Join(ep.dir, "decypharr.db")
	held, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("open abrupt SQLite store: %v", err)
	}
	httpClient := &http.Client{}
	rdClient, err := realdebrid.New(provider.Config{
		Name: rdName, AccountID: rdAccount, APIKey: rdKey, BaseURL: ep.rdBaseURL, HTTP: httpClient,
	})
	if err != nil {
		_ = held.Close()
		t.Fatalf("build abrupt realdebrid client: %v", err)
	}
	arrClient, err := arr.NewClient(arr.Config{
		Name: sonarrProfile, Type: profile.ArrSonarr, Host: ep.arrBaseURL, APIKey: arrKey, HTTP: httpClient,
		Logger: zerolog.Nop(),
	})
	if err != nil {
		_ = held.Close()
		t.Fatalf("build abrupt arr client: %v", err)
	}
	prober, err := runtime.NewProber(runtime.ProberConfig{Providers: []provider.Client{rdClient}})
	if err != nil {
		_ = held.Close()
		t.Fatalf("build abrupt prober: %v", err)
	}
	profiles := simProfiles(t, ep.arrBaseURL, profile.ActionSymlink)
	downloads := filepath.Join(ep.dir, "downloads")
	var seq atomic.Int64
	built, err := runtime.New(runtime.Config{
		Store: held, Profiles: profiles, DownloadRoot: downloads,
		MountRoot: filepath.Join(ep.dir, "mount", "__all__"),
		Stager:    api.NewFileStager(filepath.Join(ep.dir, "staging")),
		Providers: []provider.Client{rdClient},
		Arrs:      map[string]outbox.ArrClient{sonarrProfile: arrClient},
		StreamURL: func(itemID string, file store.LibraryFile) string {
			return "http://decypharr.test/strm/" + itemID + "/" + file.ID
		},
		LinkDownloader: abruptCDNDownloader{client: httpClient, baseURL: ep.cdnBaseURL},
		Prober:         prober,
		Outbox: runtime.OutboxConfig{
			PollInterval:   abruptFastTiming,
			HandlerTimeout: submitTimeout,
			Backoff:        outbox.Backoff{Base: abruptFastTiming, Cap: time.Second},
		},
		Timing: runtime.Timing{
			Poll: abruptFastTiming, RetryBase: abruptFastTiming, RetryMax: time.Second,
			ReapBase: abruptFastTiming, ReapMax: time.Second,
			SubmitTimeout: submitTimeout, SubmitGrace: simSubmitTimeout,
			PollTimeout: submitTimeout, Housekeeping: time.Hour,
			PruneInterval: simPruneInterval, FailedRetention: simFailedKeep,
		},
		Now: now,
		NewID: func() string {
			return "abrupt-" + strconv.FormatInt(seq.Add(1), 10)
		},
		Logger: zerolog.Nop(), CommandLogger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		_ = held.Close()
		t.Fatalf("build abrupt runtime: %v", err)
	}
	handler := buildAbruptQbit(t, held, built, profiles, downloads)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() {
		if runErr := built.Run(ctx); runErr != nil {
			t.Errorf("abrupt runtime Run error: %v", runErr)
		}
	})
	return &abruptStack{
		store: held, runtime: built, qbit: handler,
		stop: func() {
			cancel()
			wg.Wait()
			if closeErr := held.Close(); closeErr != nil {
				t.Errorf("close abrupt store: %v", closeErr)
			}
		},
	}
}

func buildAbruptQbit(
	t *testing.T, held *store.Store, built *runtime.Runtime, profiles profile.Registry, downloads string,
) http.Handler {
	t.Helper()
	keys := func(name string) string {
		if name == sonarrKeyEnv {
			return arrKey
		}
		return ""
	}
	gate, err := api.NewGate(api.StaticVerifier{Username: apiUser, Password: apiPassword, Token: apiToken},
		profiles, keys)
	if err != nil {
		t.Fatalf("build abrupt gate: %v", err)
	}
	sessions, err := api.NewSessions([]byte("abrupt-sessions"), 0, nil)
	if err != nil {
		t.Fatalf("build abrupt sessions: %v", err)
	}
	handler, err := qbit.New(qbit.Config{
		Reader: held, Commander: built.Commander(), Profiles: profiles, Gate: gate,
		Sessions: sessions, DownloadRoot: downloads, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("build abrupt qbit: %v", err)
	}
	return handler
}

func TestAbruptKillCrashRecoveryHelper(t *testing.T) {
	t.Parallel()
	if os.Getenv(abruptHelperEnv) != "1" {
		t.Skip("subprocess helper for TestAbruptKillCrashRecovery")
	}
	ep := abruptEndpoints{
		dir:        os.Getenv(abruptDirEnv),
		rdBaseURL:  os.Getenv(abruptRDEnv),
		arrBaseURL: os.Getenv(abruptArrEnv),
		cdnBaseURL: os.Getenv(abruptCDNEnv),
	}
	deadHash := os.Getenv(abruptDeadHashEnv)
	liveHash := os.Getenv(abruptLiveHashEnv)
	dlHash := os.Getenv(abruptDLHashEnv)

	stack := startAbruptStack(t, ep, time.Now, abruptChildTimeout)
	defer stack.stop()

	submit := func(hash, name, category string) {
		form := url.Values{"urls": {magnet(hash, name)}, "category": {category}}
		req := httptest.NewRequestWithContext(
			t.Context(), http.MethodPost, "/api/v2/torrents/add", strings.NewReader(form.Encode()),
		)
		req.Header.Set("Authorization", "Bearer "+apiToken)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		stack.qbit.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("helper qbit add %s returned %d: %s", hash, rec.Code, rec.Body)
		}
	}
	submit(deadHash, "Dead.Release.S01E01", tvCategory)
	submit(liveHash, "Live.Release.S01E02", tvCategory)
	submit(dlHash, "Book.Release", booksCategory)

	// Wait until the parent sends SIGKILL with zero graceful drain.
	<-t.Context().Done()
}

func TestAbruptKillCrashRecovery(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "decypharr.db")
	downloads := filepath.Join(dir, "downloads")
	hashes := abruptHashes{
		dead:     infohash(abruptDeadHashSeq),
		live:     infohash(abruptLiveHashSeq),
		download: infohash(abruptDLHashSeq),
	}

	rd := newDebrid()
	rd.script(hashes.dead, release{reject: true})
	rd.script(hashes.live, release{})
	rd.script(hashes.download, release{
		files: []releaseFile{{path: abruptBookRelPath, size: int64(len(abruptDownloadPayload))}},
	})
	rdHTTP := httptest.NewServer(rd)
	t.Cleanup(rdHTTP.Close)

	arrSrv := newSonarr()
	arrSrv.grabbed(hashes.dead)
	arrSrv.grabbed(hashes.live)
	arrHTTP := httptest.NewServer(arrSrv)
	t.Cleanup(arrHTTP.Close)

	cdnURL, releaseCDN := startAbruptCDN(t)
	arrHeld := arrSrv.hold(failedRoute)
	rdAddHeld := rd.holdAddFor(hashes.live)

	ep := abruptEndpoints{dir: dir, rdBaseURL: rdHTTP.URL + rdPrefix, arrBaseURL: arrHTTP.URL, cdnBaseURL: cdnURL}
	child, out := startAbruptChild(t, ep, hashes)
	waitAbruptSignal(t, arrHeld, "child outbox holds running arr_fail intent", out)
	waitAbruptSignal(t, rdAddHeld, "child runtime holds in-flight provider add", out)
	waitAbruptPartial(t, downloads, out)

	orphanedID, dlPreKillID := verifyPreKillState(t, dbPath, rd, arrSrv, hashes)

	// SIGKILL with zero graceful drain so WAL, leased running outbox intent, and .partial file stay untouched.
	if err := child.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL child helper: %v", err)
	}
	_ = child.Wait()
	arrSrv.release()
	rd.releaseAdd()
	releaseCDN()

	walState := verifyPostKillWALState(t, dbPath, hashes)

	recovered := startAbruptStack(t, ep, func() time.Time {
		return time.Now().Add(abruptClockAdvance)
	}, simSubmitTimeout)
	defer recovered.stop()

	waitAbruptQuiescent(t, recovered.store, walState)
	verifyAbruptRecovery(t, recovered.store, rd, arrSrv, walState, hashes, orphanedID, dlPreKillID)
}

func startAbruptChild(t *testing.T, ep abruptEndpoints, hashes abruptHashes) (*exec.Cmd, *syncBuffer) {
	t.Helper()
	out := &syncBuffer{}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAbruptKillCrashRecoveryHelper$")
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.Env = append(os.Environ(),
		abruptHelperEnv+"=1",
		abruptDirEnv+"="+ep.dir,
		abruptRDEnv+"="+ep.rdBaseURL,
		abruptArrEnv+"="+ep.arrBaseURL,
		abruptCDNEnv+"="+ep.cdnBaseURL,
		abruptDeadHashEnv+"="+hashes.dead,
		abruptLiveHashEnv+"="+hashes.live,
		abruptDLHashEnv+"="+hashes.download,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start abrupt crash helper: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	return cmd, out
}

func waitAbruptSignal(t *testing.T, ch <-chan struct{}, desc string, out *syncBuffer) {
	t.Helper()
	timer := time.NewTimer(abruptWaitTimeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timed out waiting for %s; child output:\n%s", desc, out.String())
	case <-t.Context().Done():
		t.Fatalf("context cancelled waiting for %s; child output:\n%s", desc, out.String())
	}
}

func findPartialFiles(root string) []string {
	var found []string
	_ = filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".decypharr-") && strings.HasSuffix(name, ".partial") {
			found = append(found, p)
		}
		return nil
	})
	return found
}

func waitAbruptPartial(t *testing.T, downloads string, out *syncBuffer) {
	t.Helper()
	ticker := time.NewTicker(abruptPollTick)
	defer ticker.Stop()
	timer := time.NewTimer(abruptWaitTimeout)
	defer timer.Stop()
	for {
		for _, p := range findPartialFiles(downloads) {
			if raw, err := os.ReadFile(p); err == nil && string(raw) == abruptPartialPrefix {
				return
			}
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("timed out waiting for non-empty .partial file under %s; child output:\n%s",
				downloads, out.String())
		case <-t.Context().Done():
			t.Fatalf("context cancelled waiting for .partial file under %s; child output:\n%s",
				downloads, out.String())
		}
	}
}

func verifyPreKillState(
	t *testing.T, dbPath string, rd *debrid, arrSrv *sonarr, hashes abruptHashes,
) (string, string) {
	t.Helper()
	walInfo, err := os.Stat(dbPath + "-wal")
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("expected non-empty SQLite WAL before SIGKILL (err=%v, info=%v)", err, walInfo)
	}
	if got := arrSrv.failed(hashes.dead); got != 1 {
		t.Fatalf("pre-SIGKILL Arr failure count for %s = %d, want 1", hashes.dead, got)
	}
	live := rd.liveIDs()
	var orphanedID, dlPreKillID string
	for _, id := range live {
		switch rd.hashOf(id) {
		case strings.ToLower(hashes.live):
			orphanedID = id
		case strings.ToLower(hashes.download):
			dlPreKillID = id
		}
	}
	if len(live) != 2 || orphanedID == "" || dlPreKillID == "" {
		t.Fatalf("pre-SIGKILL live RD torrents = %v (live=%q, dl=%q), want exactly 1 live + 1 download torrent",
			live, orphanedID, dlPreKillID)
	}
	return orphanedID, dlPreKillID
}

func verifyPostKillWALState(t *testing.T, dbPath string, hashes abruptHashes) abruptWALState {
	t.Helper()
	held, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("reopen SQLite WAL after SIGKILL: %v", err)
	}
	defer func() {
		if closeErr := held.Close(); closeErr != nil {
			t.Errorf("close inspected post-SIGKILL store: %v", closeErr)
		}
	}()

	deadGrabs, err := held.FindGrabsByLookupKey(t.Context(), hashes.dead)
	if err != nil || len(deadGrabs) != 1 || deadGrabs[0].State.Phase != grab.PhaseFailed {
		t.Fatalf("post-SIGKILL dead grab = %+v (err=%v), want 1 failed grab", deadGrabs, err)
	}
	liveGrabs, err := held.FindGrabsByLookupKey(t.Context(), hashes.live)
	if err != nil || len(liveGrabs) != 1 || liveGrabs[0].State.Phase != grab.PhaseSubmitting {
		t.Fatalf("post-SIGKILL live grab = %+v (err=%v), want 1 submitting grab", liveGrabs, err)
	}
	dlGrabs, err := held.FindGrabsByLookupKey(t.Context(), hashes.download)
	if err != nil || len(dlGrabs) != 1 || dlGrabs[0].State.Phase != grab.PhaseActing {
		t.Fatalf("post-SIGKILL download grab = %+v (err=%v), want 1 acting grab", dlGrabs, err)
	}
	partials := findPartialFiles(dlGrabs[0].State.Admission.DownloadDir)
	if len(partials) != 1 {
		t.Fatalf("post-SIGKILL partial files in %s = %v, want 1 surviving .partial file",
			dlGrabs[0].State.Admission.DownloadDir, partials)
	}
	if raw, readErr := os.ReadFile(partials[0]); readErr != nil || string(raw) != abruptPartialPrefix {
		t.Fatalf("post-SIGKILL partial file %s = %q (err=%v), want %q",
			partials[0], string(raw), readErr, abruptPartialPrefix)
	}

	deadID, liveID, dlID := deadGrabs[0].State.ID, liveGrabs[0].State.ID, dlGrabs[0].State.ID
	running, err := held.ListIntents(t.Context(), store.OutboxFilter{
		GrabID: deadID,
		Kinds:  []grab.IntentKind{grab.IntentArrFail},
		States: []store.IntentState{store.IntentRunning},
	})
	if err != nil || len(running) != 1 {
		t.Fatalf("post-SIGKILL abandoned running arr_fail intents = %+v (err=%v), want 1", running, err)
	}
	guards, err := held.ListIntents(t.Context(), store.OutboxFilter{
		GrabID: liveID,
		Kinds:  []grab.IntentKind{grab.IntentProviderDelete},
	})
	guardIdx := slices.IndexFunc(guards, func(i store.OutboxIntent) bool {
		return i.Intent.InfoHash != "" && i.State == store.IntentPending
	})
	if err != nil || guardIdx < 0 {
		t.Fatalf("post-SIGKILL BeginAdd guard for %s missing (err=%v, guards=%+v)", liveID, err, guards)
	}
	return abruptWALState{
		deadID:             deadID,
		liveID:             liveID,
		dlID:               dlID,
		abandonedArrFailID: running[0].ID,
		beginAddGuardID:    guards[guardIdx].ID,
	}
}

func waitAbruptQuiescent(t *testing.T, held *store.Store, state abruptWALState) {
	t.Helper()
	ticker := time.NewTicker(abruptPollTick)
	defer ticker.Stop()
	timer := time.NewTimer(abruptWaitTimeout)
	defer timer.Stop()
	for {
		if abruptQuiescent(t.Context(), held, state) {
			return
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("timed out waiting for post-SIGKILL recovery to reach quiescence")
		case <-t.Context().Done():
			t.Fatalf("context cancelled waiting for post-SIGKILL recovery")
		}
	}
}

func abruptQuiescent(ctx context.Context, held *store.Store, state abruptWALState) bool {
	deadSnap, deadOK, deadErr := held.GetGrab(ctx, state.deadID)
	liveSnap, liveOK, liveErr := held.GetGrab(ctx, state.liveID)
	dlSnap, dlOK, dlErr := held.GetGrab(ctx, state.dlID)
	if deadErr != nil || liveErr != nil || dlErr != nil || !deadOK || !liveOK || !dlOK {
		return false
	}
	if deadSnap.State.Phase != grab.PhaseFailed ||
		liveSnap.State.Phase != grab.PhaseComplete ||
		dlSnap.State.Phase != grab.PhaseComplete {
		return false
	}
	unsettled, err := held.ListIntents(ctx, store.OutboxFilter{
		States: []store.IntentState{store.IntentPending, store.IntentRunning},
	})
	return err == nil && len(unsettled) == 0
}

func verifyAbruptRecovery(
	t *testing.T,
	held *store.Store,
	rd *debrid,
	arrSrv *sonarr,
	state abruptWALState,
	hashes abruptHashes,
	orphanedID, dlPreKillID string,
) {
	t.Helper()
	if got := arrSrv.failed(hashes.dead); got != 1 {
		t.Errorf("post-SIGKILL Arr failure count for %s = %d, want 1", hashes.dead, got)
	}
	if got := arrSrv.failed(hashes.live); got != 0 {
		t.Errorf("post-SIGKILL Arr failure count for healthy %s = %d, want 0", hashes.live, got)
	}
	if got := arrSrv.failed(hashes.download); got != 0 {
		t.Errorf("post-SIGKILL Arr failure count for download %s = %d, want 0", hashes.download, got)
	}
	liveActiveID := verifyAbruptLiveGrab(t, held, rd, state.liveID, hashes.live, orphanedID)
	dlActiveID := verifyAbruptDownloadGrab(t, held, rd, state.dlID, hashes.download, dlPreKillID)

	wantLive := []string{liveActiveID, dlActiveID}
	slices.Sort(wantLive)
	if gotLive := rd.liveIDs(); !slices.Equal(gotLive, wantLive) {
		t.Errorf("post-SIGKILL live RD torrents = %v, want %v", gotLive, wantLive)
	}
	verifyAbruptIntents(t, held, state)
}

func verifyAbruptLiveGrab(
	t *testing.T, held *store.Store, rd *debrid, liveID, liveHash, orphanedID string,
) string {
	t.Helper()
	liveSnap, ok, err := held.GetGrab(t.Context(), liveID)
	if err != nil || !ok || !liveSnap.State.Active.Named() {
		t.Fatalf("recovered live grab %s = %+v (ok=%t, err=%v)", liveID, liveSnap, ok, err)
	}
	activeID := liveSnap.State.Active.ProviderTorrentID()
	if activeID == orphanedID {
		t.Errorf("recovered live grab %s unexpectedly kept orphaned placement %s", liveID, orphanedID)
	}
	if gotHash := rd.hashOf(activeID); gotHash != strings.ToLower(liveHash) {
		t.Errorf("recovered live grab %s placement %s hash = %q, want %q", liveID, activeID, gotHash, liveHash)
	}
	if !slices.Contains(rd.deleted(), orphanedID) {
		t.Errorf("orphaned pre-SIGKILL RD torrent %s was not deleted (deleted=%v)", orphanedID, rd.deleted())
	}
	if written := files(t, liveSnap.State.Admission.DownloadDir); len(written) == 0 {
		t.Errorf("recovered live grab %s output dir %s is empty", liveID, liveSnap.State.Admission.DownloadDir)
	}
	return activeID
}

func verifyAbruptDownloadGrab(
	t *testing.T, held *store.Store, rd *debrid, dlID, dlHash, dlPreKillID string,
) string {
	t.Helper()
	dlSnap, ok, err := held.GetGrab(t.Context(), dlID)
	if err != nil || !ok || !dlSnap.State.Active.Named() {
		t.Fatalf("recovered download grab %s = %+v (ok=%t, err=%v)", dlID, dlSnap, ok, err)
	}
	activeID := dlSnap.State.Active.ProviderTorrentID()
	if activeID != dlPreKillID {
		t.Errorf("recovered download grab %s active placement = %s, want pre-kill %s", dlID, activeID, dlPreKillID)
	}
	if gotHash := rd.hashOf(activeID); gotHash != strings.ToLower(dlHash) {
		t.Errorf("recovered download grab %s placement %s hash = %q, want %q", dlID, activeID, gotHash, dlHash)
	}
	if slices.Contains(rd.deleted(), activeID) {
		t.Errorf("recovered download grab %s placement %s was unexpectedly deleted", dlID, activeID)
	}
	dlDir := dlSnap.State.Admission.DownloadDir
	if partials := findPartialFiles(dlDir); len(partials) > 0 {
		t.Errorf("recovered download grab %s left partial files in %s: %v", dlID, dlDir, partials)
	}
	written := files(t, dlDir)
	if len(written) != 1 {
		t.Fatalf("recovered download grab %s files in %s = %v, want 1 completed file", dlID, dlDir, written)
	}
	raw, readErr := os.ReadFile(filepath.Join(dlDir, written[0]))
	if readErr != nil || string(raw) != abruptDownloadPayload {
		t.Errorf("recovered download file %s = %q (err=%v), want %q",
			written[0], string(raw), readErr, abruptDownloadPayload)
	}
	return activeID
}

func verifyAbruptIntents(t *testing.T, held *store.Store, state abruptWALState) {
	t.Helper()
	intents, err := held.ListIntents(t.Context(), store.OutboxFilter{})
	if err != nil {
		t.Fatalf("list post-SIGKILL intents: %v", err)
	}
	var unused bytes.Buffer
	foundArrFail := false
	foundGuard := false
	for _, intent := range intents {
		if intent.State != store.IntentDone {
			fmt.Fprintf(&unused, "%+v\n", intent)
		}
		if intent.ID == state.abandonedArrFailID &&
			intent.Intent.GrabID == state.deadID &&
			intent.Intent.Kind == grab.IntentArrFail &&
			intent.State == store.IntentDone {
			foundArrFail = true
		}
		if intent.ID == state.beginAddGuardID &&
			intent.Intent.GrabID == state.liveID &&
			intent.Intent.Kind == grab.IntentProviderDelete &&
			intent.State == store.IntentDone {
			foundGuard = true
		}
	}
	if unused.Len() > 0 {
		t.Errorf("expected all post-SIGKILL intents to be done, found:\n%s", unused.String())
	}
	if !foundArrFail {
		t.Errorf("abandoned arr_fail intent id=%d for %s missing or not done in %+v",
			state.abandonedArrFailID, state.deadID, intents)
	}
	if !foundGuard {
		t.Errorf("BeginAdd guard intent id=%d for %s missing or not done in %+v",
			state.beginAddGuardID, state.liveID, intents)
	}
}
