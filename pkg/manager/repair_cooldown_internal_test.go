package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/appendstore"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/kvstore"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/pkg/debrid/providers/realdebrid"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/repair"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

type scriptedProvider struct {
	replacementProvider

	name     string
	refuse   error
	check    func(*types.Torrent) (*types.Torrent, error)
	submits  atomic.Int64
	onSubmit func()
}

func (c *scriptedProvider) Config() config.Debrid {
	return config.Debrid{Name: c.name, Provider: "torbox"}
}

func (c *scriptedProvider) SubmitMagnet(_ context.Context, torrent *types.Torrent) (*types.Torrent, error) {
	c.submits.Add(1)
	if c.onSubmit != nil {
		c.onSubmit()
	}
	if c.refuse != nil {
		return nil, c.refuse
	}
	torrent.ID, torrent.Debrid, torrent.Status = "new", c.name, types.TorrentStatusDownloaded
	torrent.Files = map[string]types.File{"a.mkv": {Name: "a.mkv", ID: "file"}}
	return torrent, nil
}

func (c *scriptedProvider) CheckStatus(_ context.Context, torrent *types.Torrent) (*types.Torrent, error) {
	if c.check != nil {
		return c.check(torrent)
	}
	return torrent, nil
}

func decliner(name string) *scriptedProvider {
	return &scriptedProvider{name: name, refuse: errors.New(name + " refused")}
}

type cooldownHarness struct {
	m        *Manager
	entry    *storage.Entry
	path     string
	confirms atomic.Int64
}

func newCooldownHarness(t *testing.T, providers ...*scriptedProvider) *cooldownHarness {
	t.Helper()
	m, entry := newGiveUpTestManager(t, &queueArr{downloadIDs: []string{strings.ToUpper(droppedHash)}},
		&fakeArrRecovery{})
	entry.ActiveProvider = "removed"
	entry.Providers = map[string]*storage.ProviderEntry{
		"removed": {Provider: "removed", ID: "old", Status: types.TorrentStatusDownloaded},
	}
	saveBad(t, m, entry, false)
	h := &cooldownHarness{m: m, entry: entry, path: filepath.Join(t.TempDir(), "db", cooldownFileName)}
	m.badRecheckDelay = time.Hour
	m.confirmBroken = func(context.Context, *storage.Entry) repair.Verdict {
		h.confirms.Add(1)
		return repair.VerdictBroken
	}
	order := make([]string, len(providers))
	for i, provider := range providers {
		m.clients.Store(provider.name, provider)
		order[i] = provider.name
	}
	h.restart(t, order...)
	return h
}

func (h *cooldownHarness) restart(t *testing.T, order ...string) {
	t.Helper()
	if h.m.fixer != nil {
		if err := h.m.fixer.repairs.close(); err != nil {
			t.Fatal(err)
		}
	}
	h.m.fixer = NewFixer(h.m)
	h.m.fixer.providerOrder = order
	if err := h.m.fixer.repairs.open(h.path, time.Now(), zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	table := &h.m.fixer.repairs
	t.Cleanup(func() { _ = table.close() })
}

func (h *cooldownHarness) fix(t *testing.T) (*FixResult, error) {
	t.Helper()
	return h.m.fixer.FixTorrent(t.Context(), h.entry, false)
}

func (h *cooldownHarness) recheckWanted() bool {
	h.m.failer.mu.Lock()
	defer h.m.failer.mu.Unlock()
	_, ok := h.m.failer.items[droppedHash]
	return ok
}

func (h *cooldownHarness) assertNoVerdict(t *testing.T) {
	t.Helper()
	if n := h.confirms.Load(); n != 0 {
		t.Fatalf("give-up checks = %d, want 0", n)
	}
	if storedBad(t, h.m) {
		t.Fatal("the entry was marked bad")
	}
	if h.recheckWanted() {
		t.Fatal("the Arr decision was asked for")
	}
}

func deferredUntil(t *testing.T, err error) time.Time {
	t.Helper()
	deferred, ok := errors.AsType[*repair.DeferredError](err)
	if !ok || !errors.Is(err, repair.ErrRepairDeferred) {
		t.Fatalf("error = %v, want a deferred repair", err)
	}
	return deferred.Until
}

func TestAProviderCoolingSinceBeforeARestartDefersTheGiveUp(t *testing.T) {
	t.Parallel()
	first, second := decliner("a"), decliner("b")
	h := newCooldownHarness(t, first, second)
	h.m.fixer.repairs.refuse(droppedHash, "a", time.Now().Add(-time.Hour))
	h.restart(t, "a", "b")
	restored, cooling := h.m.fixer.repairs.cooling(droppedHash, "a", time.Now())
	if !cooling {
		t.Fatal("the refusal did not survive the restart")
	}

	result, err := h.fix(t)

	until := deferredUntil(t, err)
	if !until.Equal(restored) || result.AttemptsCount != 1 {
		t.Fatalf("until = %v, attempts = %d; want %v after one attempt", until, result.AttemptsCount, restored)
	}
	if first.submits.Load() != 0 || second.submits.Load() != 1 {
		t.Fatalf("submits = %d and %d, want only b asked", first.submits.Load(), second.submits.Load())
	}
	h.assertNoVerdict(t)

	h.restart(t, "a", "b")
	for _, name := range []string{"a", "b"} {
		if end, ok := h.m.fixer.repairs.cooling(droppedHash, name, time.Now()); !ok || !end.Equal(restored) {
			t.Fatalf("%s cools until %v, %v; want the two to end together at %v", name, end, ok, restored)
		}
		if _, ok := h.m.fixer.repairs.cooling(droppedHash, name, restored); ok {
			t.Fatalf("%s is still skipped when the first cooldown ends", name)
		}
	}
	if _, err = h.fix(t); errors.Is(err, repair.ErrRepairDeferred) || err == nil {
		t.Fatalf("error = %v, want a give-up once both are tried", err)
	}
	if !storedBad(t, h.m) {
		t.Fatal("the entry was not marked bad after every provider refused")
	}
}

func TestARepairWithEveryProviderCoolingIsDeferred(t *testing.T) {
	t.Parallel()
	only := decliner("a")
	h := newCooldownHarness(t, only)
	h.m.fixer.repairs.refuse(droppedHash, "a", time.Now())

	for range 2 {
		result, err := h.fix(t)
		deferredUntil(t, err)
		if result.Success || result.AttemptsCount != 0 {
			t.Fatalf("result = %+v, want no attempt", result)
		}
	}

	if only.submits.Load() != 0 {
		t.Fatalf("submits = %d, want 0", only.submits.Load())
	}
	h.assertNoVerdict(t)
}

func TestAWaitingCallerSeesTheDeferral(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		client := &healProvider{}
		client.submit = func(context.Context, *types.Torrent) (*types.Torrent, error) {
			<-release
			return nil, errors.New("provider refused")
		}
		h := newHealHarness(t, client)
		h.fixer.manager.fixer = h.fixer
		h.fixer.providerOrder = []string{"cooling", "remaining"}
		h.fixer.repairs.fail(h.entry.InfoHash, "cooling", time.Now())
		results := make(chan error, 2)
		for range 2 {
			go func() { results <- h.fixer.manager.ReinsertEntry(t.Context(), h.entry) }()
			synctest.Wait()
		}
		close(release)

		for range 2 {
			deferredUntil(t, <-results)
		}
		if h.confirms.Load() != 0 {
			t.Fatal("a deferred repair gave up")
		}
	})
}

func TestTheBadRecheckWaitsForAnUntriedProvider(t *testing.T) {
	t.Parallel()
	h := newCooldownHarness(t, decliner("a"))
	h.m.fixer.repairs.refuse(droppedHash, "a", time.Now())
	saveBad(t, h.m, h.entry, true)
	_, err := h.fix(t)
	deferredUntil(t, err)

	h.m.recheckBad(t.Context(), droppedHash)

	if h.recheckWanted() || !storedBad(t, h.m) {
		t.Fatal("a deferred repair let the Arr decision through, or cleared the mark")
	}
	h.m.fixer.repairs.reset(droppedHash)
	h.m.recheckBad(t.Context(), droppedHash)
	if !h.recheckWanted() {
		t.Fatal("no Arr decision once nothing is waiting")
	}
}

func TestABootRecheckLeavesTheGrabWhileARestoredCooldownIsActive(t *testing.T) {
	t.Parallel()
	h := newCooldownHarness(t, decliner("a"), decliner("b"))
	h.m.fixer.repairs.refuse(droppedHash, "a", time.Now().Add(-time.Hour))
	h.m.fixer.repairs.refuse(droppedHash, "b", time.Now())
	saveBad(t, h.m, h.entry, true)
	h.restart(t, "a", "b")
	first, _ := h.m.fixer.repairs.cooling(droppedHash, "a", time.Now())

	h.m.recheckBad(t.Context(), droppedHash)

	if h.recheckWanted() || !storedBad(t, h.m) {
		t.Fatal("the boot recheck decided the grab while a restored cooldown was active")
	}
	if until, ok := h.m.fixer.repairs.untried(droppedHash, time.Now()); !ok || !until.Equal(first) {
		t.Fatalf("untried until %v, %v; want the earliest restored cooldown %v", until, ok, first)
	}
	if until, ok := h.m.fixer.repairs.untried(droppedHash, first); !ok || !until.After(first) {
		t.Fatalf("untried until %v, %v; want the later restored cooldown", until, ok)
	}
	if _, ok := h.m.fixer.repairs.untried(droppedHash, first.Add(reinsertCooldown)); ok {
		t.Fatal("still untried after every restored cooldown ended")
	}

	h.m.fixer.repairs.reset(droppedHash)
	h.m.recheckBad(t.Context(), droppedHash)
	if !h.recheckWanted() {
		t.Fatal("no Arr decision once no restored cooldown is left")
	}
}

func TestALaterDeferralKeepsTheDecisionOfACompleteGiveUp(t *testing.T) {
	t.Parallel()
	h := newCooldownHarness(t, decliner("a"))
	if _, err := h.fix(t); err == nil || errors.Is(err, repair.ErrRepairDeferred) {
		t.Fatalf("error = %v, want a give-up", err)
	}
	_, err := h.fix(t)
	deferredUntil(t, err)

	h.m.recheckBad(t.Context(), droppedHash)

	if !h.recheckWanted() {
		t.Fatal("the give-up every provider was tried for lost its Arr decision")
	}
}

func TestOnlyAProviderAnswerSurvivesARestart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err  error
		kept bool
	}{
		"refusal":   {err: customerror.ErrTorrentBlocked, kept: true},
		"5xx":       {err: customerror.NewProviderStatusError(errors.New("502"), 502), kept: true},
		"transport": {err: &net.OpError{Op: "dial", Err: errors.New("refused")}},
		"deadline":  {err: context.DeadlineExceeded},
		"throttled": {err: &request.ThrottledError{RetryAfter: time.Minute}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newCooldownHarness(t, &scriptedProvider{name: "a", refuse: tc.err})
			_, _ = h.fix(t)
			if _, ok := h.m.fixer.repairs.cooling(droppedHash, "a", time.Now()); !ok {
				t.Fatal("the failure started no cooldown in this process")
			}
			h.restart(t, "a")
			if _, ok := h.m.fixer.repairs.cooling(droppedHash, "a", time.Now()); ok != tc.kept {
				t.Fatalf("cooling after a restart = %v, want %v", ok, tc.kept)
			}
		})
	}
	t.Run("missing client", func(t *testing.T) {
		t.Parallel()
		h := newCooldownHarness(t)
		h.m.fixer.providerOrder = []string{"gone"}
		_, _ = h.fix(t)
		h.restart(t, "gone")
		if _, ok := h.m.fixer.repairs.cooling(droppedHash, "gone", time.Now()); ok {
			t.Fatal("a local failure was written to disk")
		}
	})
}

func TestOnlyAVerdictDeletesTheSubmittedTorrent(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err    error
		status types.TorrentStatus
		delete bool
	}{
		"transport": {err: &net.OpError{Op: "read", Err: errors.New("reset")}},
		"5xx":       {err: customerror.NewProviderStatusError(errors.New("503"), 503)},
		"deadline":  {err: context.DeadlineExceeded},
		"throttled": {err: &request.ThrottledError{RetryAfter: time.Minute}},
		"unfinished": {
			err: errors.Join(customerror.ErrProviderStatusTimeout, customerror.ErrMagnetNotConverted),
		},
		"unexplained":    {err: errors.New("unexpected answer")},
		"not cached":     {err: customerror.ErrTorrentNotCached, delete: true},
		"blocked":        {err: customerror.ErrTorrentBlocked, delete: true},
		"release failed": {err: customerror.ErrReleaseFailed, delete: true},
		"slot limit":     {err: customerror.ErrTooManyActiveDownloads},
		"no video":       {err: realdebrid.ErrNoAllowedFiles, delete: true},
		"error status": {
			err: errors.New("torrent is dead"), status: types.TorrentStatusError, delete: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := &scriptedProvider{name: "a"}
			client.check = func(torrent *types.Torrent) (*types.Torrent, error) {
				if tc.status != "" {
					torrent.Status = tc.status
				}
				return torrent, tc.err
			}
			h := newCooldownHarness(t, client)
			if _, err := h.fix(t); err == nil {
				t.Fatal("a failed status check repaired the entry")
			}
			closePlacements(t, h.m)
			want := int64(0)
			if tc.delete {
				want = 1
			}
			if got := client.deletions.Load(); got != want {
				t.Fatalf("deletes = %d, want %d", got, want)
			}
		})
	}
}

func TestResetRemovesTheRowsFromDisk(t *testing.T) {
	t.Parallel()
	h := newCooldownHarness(t)
	h.m.fixer.repairs.refuse("KEY", "a", time.Now())
	h.m.fixer.repairs.refuse("key", "b/c", time.Now())
	h.m.fixer.repairs.refuse("other", "a", time.Now())
	h.restart(t)

	h.m.fixer.repairs.reset("Key")
	h.restart(t)

	for _, provider := range []string{"a", "b/c"} {
		if _, ok := h.m.fixer.repairs.cooling("key", provider, time.Now()); ok {
			t.Fatalf("%s is still cooling after a reset and a restart", provider)
		}
	}
	if _, ok := h.m.fixer.repairs.cooling("other", "a", time.Now()); !ok {
		t.Fatal("the reset dropped another entry's row")
	}
}

func cooldownFile(t *testing.T, path string) *kvstore.Store {
	t.Helper()
	store, err := kvstore.Open(path, appendstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestOpeningDropsEndedRowsAndKeepsUnknownKinds(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), cooldownFileName)
	store := cooldownFile(t, path)
	rows := map[string]cooldownRow{
		"ended": {
			Kind: rowReinsertRefused, Key: "k",
			Providers: map[string]time.Time{"ended": time.Now().Add(-time.Minute)},
		},
		"unknown": {
			Kind: "later_kind", Key: "k",
			Providers: map[string]time.Time{"unknown": time.Now().Add(time.Hour)},
		},
	}
	for _, row := range rows {
		key, err := row.storeKey()
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		if err = store.Put(key, data, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Put("junk", []byte("{"), nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	var table repairTable
	if err := table.open(path, time.Now(), zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	if table.size() != 0 {
		t.Fatalf("table size = %d, want no row acted on", table.size())
	}
	if err := table.close(); err != nil {
		t.Fatal(err)
	}

	store = cooldownFile(t, path)
	t.Cleanup(func() { _ = store.Close() })
	var kept []string
	if err := store.ForEach(func(_ string, value []byte) error {
		var row cooldownRow
		if json.Unmarshal(value, &row) == nil {
			kept = append(kept, slices.Collect(maps.Keys(row.Providers))...)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(kept, []string{"unknown"}) {
		t.Fatalf("rows kept = %v, want only the unknown kind", kept)
	}
}

func TestAResetTornByACrashClearsEveryProviderOrNone(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), cooldownFileName)
	apply := func(change func(*repairTable)) []byte {
		var table repairTable
		if err := table.open(path, time.Now(), zerolog.Nop()); err != nil {
			t.Fatal(err)
		}
		change(&table)
		if err := table.close(); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := apply(func(table *repairTable) {
		table.refuse("k", "a", time.Now())
		table.refuse("k", "b", time.Now())
	})
	after := apply(func(table *repairTable) { table.reset("k") })
	if len(after) <= len(before) || !bytes.HasPrefix(after, before) {
		t.Fatal("the reset was not appended to the refusals")
	}

	for cut := len(before); cut <= len(after); cut++ {
		torn := filepath.Join(t.TempDir(), cooldownFileName)
		if err := os.WriteFile(torn, after[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		var table repairTable
		if err := table.open(torn, time.Now(), zerolog.Nop()); err != nil {
			t.Fatalf("cut at %d: %v", cut, err)
		}
		_, a := table.cooling("k", "a", time.Now())
		_, b := table.cooling("k", "b", time.Now())
		if err := table.close(); err != nil {
			t.Fatal(err)
		}
		if a != b || (cut == len(after) && a) {
			t.Fatalf("cut at %d of %d: a cooling = %v, b cooling = %v", cut, len(after), a, b)
		}
	}
}

func TestAShortenedCooldownDoesNotReviveAnExpiredRow(t *testing.T) {
	t.Parallel()
	h := newCooldownHarness(t, decliner("a"),
		&scriptedProvider{name: "b", refuse: &net.OpError{Op: "dial", Err: errors.New("refused")}})
	h.m.fixer.repairs.refuse(droppedHash, "b", time.Now().Add(-reinsertCooldown-time.Minute))
	h.m.fixer.repairs.refuse(droppedHash, "a", time.Now().Add(-time.Hour))

	_, err := h.fix(t)
	deferredUntil(t, err)
	h.restart(t, "a", "b")

	if _, ok := h.m.fixer.repairs.cooling(droppedHash, "b", time.Now()); ok {
		t.Fatal("a transport failure was written to disk over an expired refusal")
	}
	if _, ok := h.m.fixer.repairs.cooling(droppedHash, "a", time.Now()); !ok {
		t.Fatal("the live refusal was lost")
	}
}

func TestAnUnopenableCooldownFileLeavesTheTableInMemory(t *testing.T) {
	t.Parallel()
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var table repairTable
	if err := table.open(filepath.Join(blocker, cooldownFileName), time.Now(), zerolog.Nop()); err == nil {
		t.Fatal("opened a file under a file")
	}
	table.refuse("k", "a", time.Now())
	if _, ok := table.cooling("k", "a", time.Now()); !ok {
		t.Fatal("no cooldown without a store")
	}
	table.reset("k")
	if err := table.close(); err != nil {
		t.Fatal(err)
	}
}

func TestTheCooldownFileIsInvisibleToThePreviousStorage(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "db")
	openStorage := func() *storage.Storage {
		store, err := storage.NewStorage(dir, storage.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	names := func() []string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, len(entries))
		for i, entry := range entries {
			out[i] = entry.Name()
		}
		return out
	}
	store := openStorage()
	if err := store.AddOrUpdate(&storage.Entry{InfoHash: droppedHash, Name: "kept"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	before := names()
	if slices.Contains(before, cooldownFileName) {
		t.Fatalf("storage already uses %s", cooldownFileName)
	}

	var table repairTable
	path := filepath.Join(dir, cooldownFileName)
	if err := table.open(path, time.Now(), zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	table.refuse(droppedHash, "a", time.Now())
	if err := table.close(); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	store = openStorage()
	entry, err := store.Get(droppedHash)
	if err != nil || entry.Name != "kept" {
		t.Fatalf("entry = %+v, %v; want it unchanged", entry, err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(written, after) {
		t.Fatalf("the storage touched the cooldown file: %v", err)
	}
}

func TestUpgradePruningLegacyCooldownKeyPreservesLiveEntryRow(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), cooldownFileName)
	raw, err := kvstore.Open(path, appendstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	legacyKey := droppedHash + "\x00a"
	legacyVal, _ := json.Marshal(struct {
		InfoHash string    `json:"infohash"`
		Provider string    `json:"provider"`
		Until    time.Time `json:"until"`
	}{InfoHash: droppedHash, Provider: "a", Until: time.Now().Add(time.Hour)})
	if err = raw.Put(legacyKey, legacyVal, nil); err != nil {
		t.Fatal(err)
	}
	if err = raw.Close(); err != nil {
		t.Fatal(err)
	}

	var table repairTable
	if err = table.open(path, time.Now(), zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	table.refuse(droppedHash, "a", time.Now())
	if err = table.close(); err != nil {
		t.Fatal(err)
	}

	var reloaded repairTable
	if err = reloaded.open(path, time.Now(), zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.cooling(droppedHash, "a", time.Now()); !ok {
		t.Fatal("live cooldown was lost on first reload after upgrade")
	}
	if err = reloaded.close(); err != nil {
		t.Fatal(err)
	}

	var third repairTable
	if err = third.open(path, time.Now(), zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	if _, ok := third.cooling(droppedHash, "a", time.Now()); !ok {
		t.Fatal("live cooldown was deleted on second reload by a leftover legacy row")
	}
	if err = third.close(); err != nil {
		t.Fatal(err)
	}
}
