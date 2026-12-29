package replay_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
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
	simOps            = 6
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
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

// simGrab records what the simulation oracle knows about one accepted grab.
type simGrab struct {
	id               string
	hash             string
	name             string
	slot             int
	terminalExpected bool
	deleted          bool
	completedDir     string
	completedFiles   []string
	activePlacement  string
}

type simRunner struct {
	tb        testing.TB
	dir       string
	db        string
	downloads string
	mount     string
	staging   string
	client    *http.Client
	rd        *debrid
	arr       *sonarr
	profiles  profile.Registry
	ids       atomic.Int64
	seq       int

	store   *store.Store
	runtime *runtime.Runtime
	qbit    http.Handler
	halt    func()

	grabs     []*simGrab
	bySlot    [simSlots]*simGrab
	restarted bool
	problems  []string
}

func newSimRunner(tb testing.TB, dir string) *simRunner {
	tb.Helper()
	rd, arrSrv := newDebrid(), newSonarr()
	tr := directTransport{hosts: map[string]http.Handler{
		"api.rd.test": rd,
		"cdn.test":    rd,
		"sonarr.test": arrSrv,
	}}
	return &simRunner{
		tb:        tb,
		dir:       dir,
		db:        filepath.Join(dir, "decypharr.db"),
		downloads: filepath.Join(dir, "downloads"),
		mount:     filepath.Join(dir, "mount", "__all__"),
		staging:   filepath.Join(dir, "staging"),
		client:    &http.Client{Transport: tr},
		rd:        rd,
		arr:       arrSrv,
		profiles:  defaultProfiles(tb, true),
	}
}

func (r *simRunner) failf(format string, args ...any) {
	r.problems = append(r.problems, fmt.Sprintf(format, args...))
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
		Prober: prober,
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
	r.halt = func() {
		cancel()
		wg.Wait()
	}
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
	if r.halt == nil {
		return
	}
	r.halt()
	r.halt = nil
	if err := r.store.Close(); err != nil {
		r.failf("close SQLite store: %v", err)
	}
	r.store, r.runtime, r.qbit = nil, nil, nil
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
		if len(r.grabs) == 0 {
			return
		}
		r.restarted = true
		r.stop()
		r.start()
		synctest.Wait()
	case opTick:
		if len(r.grabs) == 0 {
			return
		}
		<-time.After(simTickStep)
		synctest.Wait()
	}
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
	form := url.Values{"urls": {magnet(hash, name)}, "category": {tvCategory}}
	rec := r.qbitCall(http.MethodPost, "torrents/add", strings.NewReader(form.Encode()),
		"application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK {
		r.failf("qbit add %s returned %d: %s", hash, rec.Code, rec.Body)
		return
	}
	held, err := r.store.FindGrabsByLookupKey(r.tb.Context(), hash)
	if err != nil || len(held) == 0 {
		r.failf("ghost grab: accepted %s has no SQLite row (err=%v)", hash, err)
		return
	}
	g := &simGrab{
		id:               held[0].State.ID,
		hash:             hash,
		name:             name,
		slot:             slot,
		terminalExpected: terminal,
	}
	r.grabs = append(r.grabs, g)
	r.bySlot[slot] = g
	synctest.Wait()
}

func (r *simRunner) injectOutage(variant int) {
	switch variant {
	case 0:
		r.rd.fail(routeInfo, cloudflareDown, simOutageCount)
	case 1:
		r.rd.fail(routeInfo, http.StatusTooManyRequests, simOutageCount)
		r.rd.fail(routeSelect, http.StatusTooManyRequests, 1)
	case 2:
		r.rd.fail(routeInfo, http.StatusInternalServerError, simOutageCount)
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
		if byID, err := r.grabsByID(); err == nil {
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
	if o.kind != opCrashRestart {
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
	if len(r.problems) > 0 {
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
	r.verifyGrabsAndArr(grabs, items, intents)
	r.verifySQLiteInvariants(grabs, items, intents)
}

func (r *simRunner) verifyGrabsAndArr(
	grabs []store.GrabSnapshot, items []store.LibraryItemSnapshot, intents []store.OutboxIntent,
) {
	byID := make(map[string]store.GrabSnapshot, len(grabs))
	for _, g := range grabs {
		byID[g.State.ID] = g
	}
	itemsByID := make(map[string]store.LibraryItemSnapshot, len(items))
	for _, item := range items {
		itemsByID[item.ID] = item
	}
	deletedIDs := r.rd.deleted()
	for _, g := range r.grabs {
		held, found := byID[g.id]
		if g.deleted {
			r.verifyDeletedGrab(g, held, found)
			continue
		}
		if !found {
			r.failf("ghost grab: accepted non-deleted grab %s has no DB row after recovery", g.id)
			continue
		}
		if g.terminalExpected {
			r.verifyTerminalGrab(g, held, intents)
			continue
		}
		r.verifyHealthyGrab(g, held, itemsByID, deletedIDs)
	}
}

func (r *simRunner) verifyDeletedGrab(g *simGrab, held store.GrabSnapshot, found bool) {
	if found {
		r.failf("deleted grab %s still exists in phase %s", g.id, held.State.Phase)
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
	if !held.State.Active.Named() {
		r.failf("healthy complete grab %s has no active placement", g.id)
	} else {
		pid := held.State.Active.ProviderTorrentID()
		if !r.rd.live(pid) || slices.Contains(deletedIDs, pid) {
			r.failf("unconfirmed provider delete: healthy grab %s placement %s was deleted", g.id, pid)
		}
	}
	item, found := itemsByID[g.hash]
	if !found || item.Bad || len(item.Files) == 0 {
		r.failf("healthy complete grab %s missing library item (found=%t, bad=%t, files=%d)",
			g.id, found, item.Bad, len(item.Files))
	}
	dir := held.State.Admission.DownloadDir
	if written := files(r.tb, dir); len(written) == 0 {
		r.failf("cross-grab delete or missing output: grab %s dir %s is empty", g.id, dir)
	}
}

func (r *simRunner) verifySQLiteInvariants(
	grabs []store.GrabSnapshot, items []store.LibraryItemSnapshot, intents []store.OutboxIntent,
) {
	ctx := r.tb.Context()
	refCounts := r.collectPlacementRefs(grabs, items)
	for pid, want := range refCounts {
		got, countErr := r.store.PlacementReferenceCount(ctx, rdName, rdAccount, pid)
		if countErr != nil || got != want {
			r.failf("SQLite invariant: placement %s refcount=%d (err=%v), want %d", pid, got, countErr, want)
		}
	}
	for _, intent := range intents {
		if intent.State != store.IntentDone && intent.State != store.IntentCancelled {
			r.failf("SQLite invariant: unsettled outbox intent remains: %+v", intent)
		}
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

func runSim(t *testing.T, shardDir string, templateDB []byte, runSeq int, ops []simOp) []string {
	t.Helper()
	seedDir := filepath.Join(shardDir, "run-"+strconv.Itoa(runSeq))
	if err := os.MkdirAll(seedDir, simDirPerm); err != nil {
		return []string{fmt.Sprintf("mkdir seed dir: %v", err)}
	}
	defer func() { _ = os.RemoveAll(seedDir) }()
	if err := os.WriteFile(filepath.Join(seedDir, "decypharr.db"), templateDB, simFilePerm); err != nil {
		return []string{fmt.Sprintf("seed template SQLite db: %v", err)}
	}

	var problems []string
	synctest.Test(t, func(t *testing.T) {
		r := newSimRunner(t, seedDir)
		defer r.stop()
		r.start()
		synctest.Wait()
		for i, o := range ops {
			r.apply(o)
			r.checkStep(o)
			if len(r.problems) > 0 {
				problems = append([]string{fmt.Sprintf("after step %d (%v):", i+1, o)}, r.problems...)
				return
			}
		}
		r.settle()
		if len(r.problems) == 0 {
			r.verifyFinal()
		}
		problems = r.problems
	})
	return problems
}

func TestCrashRecoverySimulation(t *testing.T) {
	t.Parallel()
	templateDB := buildTemplateDB(t)
	for shard := range int64(simShards) {
		t.Run(fmt.Sprintf("shard %d", shard), func(t *testing.T) {
			t.Parallel()
			shardDir := t.TempDir()
			runSeq := 0
			proptest.CheckWhy(t, proptest.Config{Seeds: simSeeds / simShards}, func(seed int64) []simOp {
				return generateSim(seed*simShards - shard)
			}, func(ops []simOp) []string {
				runSeq++
				return runSim(t, shardDir, templateDB, runSeq, ops)
			}, simplifySim)
		})
	}
}
