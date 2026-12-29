package manager

import (
	"context"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// reinsertCooldown is how long a provider that refused a re-insert is skipped for the same entry.
const reinsertCooldown = 6 * time.Hour

type keyRepair struct {
	run           *FixerRequest
	failedUntil   map[string]time.Time
	restored      map[string]bool
	gaveUp        bool
	deferredUntil time.Time
}

// repairTable holds, per entry key, the repair that is running and the providers that refused a re-insert until
// their cooldown ends. A key with neither is not kept. mu is never held across storage or disk, so a caller may hold
// a stripe, but begin is called outside any stripe.
type repairTable struct {
	mu   sync.Mutex
	keys map[string]*keyRepair

	disk  sync.Mutex
	rows  *cooldownStore
	saved map[string]map[string]time.Time
}

func (t *repairTable) open(path string, now time.Time, logger zerolog.Logger) error {
	rows, err := openCooldownStore(path, logger)
	if err != nil {
		return err
	}
	live, err := rows.load(now)
	if err != nil {
		_ = rows.close()
		return err
	}
	t.disk.Lock()
	defer t.disk.Unlock()
	t.rows = rows
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, row := range live {
		for provider, until := range row.Providers {
			t.setLocked(row.Key, provider, until)
			t.noteSaved(row.Key, provider, until)
			k := t.entry(row.Key)
			if k.restored == nil {
				k.restored = make(map[string]bool)
			}
			k.restored[provider] = true
		}
	}
	return nil
}

func (t *repairTable) close() error {
	t.disk.Lock()
	defer t.disk.Unlock()
	rows := t.rows
	t.rows = nil
	return rows.close()
}

func (t *repairTable) noteSaved(key, provider string, until time.Time) {
	if t.saved == nil {
		t.saved = make(map[string]map[string]time.Time)
	}
	if t.saved[key] == nil {
		t.saved[key] = make(map[string]time.Time)
	}
	t.saved[key][provider] = until
}

func (t *repairTable) savedRow(key string, now time.Time) cooldownRow {
	providers := t.saved[key]
	maps.DeleteFunc(providers, func(_ string, until time.Time) bool { return !until.After(now) })
	return cooldownRow{Kind: rowReinsertRefused, Key: key, Providers: maps.Clone(providers)}
}

func (t *repairTable) entry(key string) *keyRepair {
	if t.keys == nil {
		t.keys = make(map[string]*keyRepair)
	}
	k := t.keys[key]
	if k == nil {
		k = &keyRepair{}
		t.keys[key] = k
	}
	return k
}

func (t *repairTable) prune(key string, k *keyRepair) {
	if k.run == nil && len(k.failedUntil) == 0 {
		delete(t.keys, key)
	}
}

// begin registers req as key's repair and reports true, or returns the repair already running and false.
func (t *repairTable) begin(key string, req *FixerRequest) (*FixerRequest, bool) {
	key = strings.ToLower(key)
	t.mu.Lock()
	defer t.mu.Unlock()
	k := t.entry(key)
	if k.run != nil {
		return k.run, false
	}
	k.run = req
	return req, true
}

// end clears key's running repair.
func (t *repairTable) end(key string) {
	key = strings.ToLower(key)
	t.mu.Lock()
	defer t.mu.Unlock()
	if k := t.keys[key]; k != nil {
		k.run = nil
		t.prune(key, k)
	}
}

// running reports whether a repair of key is running.
func (t *repairTable) running(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := t.keys[strings.ToLower(key)]
	return k != nil && k.run != nil
}

// cooling reports whether provider is skipped for key at now, and until when.
func (t *repairTable) cooling(key, provider string, now time.Time) (time.Time, bool) {
	key = strings.ToLower(key)
	t.mu.Lock()
	defer t.mu.Unlock()
	k := t.keys[key]
	if k == nil {
		return time.Time{}, false
	}
	until, ok := k.failedUntil[provider]
	if ok && now.Before(until) {
		return until, true
	}
	delete(k.failedUntil, provider)
	t.prune(key, k)
	return time.Time{}, false
}

func (t *repairTable) setLocked(key, provider string, until time.Time) {
	k := t.entry(key)
	if k.failedUntil == nil {
		k.failedUntil = make(map[string]time.Time)
	}
	k.failedUntil[provider] = until
	delete(k.restored, provider)
}

// fail records that provider refused a re-insert of key; it is skipped until the cooldown ends.
func (t *repairTable) fail(key, provider string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setLocked(strings.ToLower(key), provider, now.Add(reinsertCooldown))
}

func (t *repairTable) refuse(key, provider string, now time.Time) {
	key = strings.ToLower(key)
	until := now.Add(reinsertCooldown)
	t.disk.Lock()
	defer t.disk.Unlock()
	t.mu.Lock()
	t.setLocked(key, provider, until)
	t.mu.Unlock()
	if t.rows == nil {
		return
	}
	t.noteSaved(key, provider, until)
	t.rows.put(t.savedRow(key, now))
}

func (t *repairTable) shorten(key string, providers []string, until, now time.Time) {
	if !until.After(now) {
		return
	}
	key = strings.ToLower(key)
	t.disk.Lock()
	defer t.disk.Unlock()
	rewrite := false
	t.mu.Lock()
	currentNow := time.Now()
	if currentNow.After(now) {
		now = currentNow
	}
	k := t.keys[key]
	if !until.After(now) || k == nil {
		t.mu.Unlock()
		return
	}
	for _, provider := range providers {
		current, ok := k.failedUntil[provider]
		if !ok || !current.After(until) {
			continue
		}
		k.failedUntil[provider] = until
		if saved, onDisk := t.saved[key][provider]; onDisk && saved.Equal(current) {
			t.noteSaved(key, provider, until)
			rewrite = true
		}
	}
	t.mu.Unlock()
	if rewrite {
		t.rows.put(t.savedRow(key, now))
	}
}

func (t *repairTable) postpone(key string, until time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if k := t.keys[strings.ToLower(key)]; k != nil {
		k.deferredUntil = until
	}
}

func (t *repairTable) concluded(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if k := t.keys[strings.ToLower(key)]; k != nil {
		k.gaveUp = true
	}
}

func (t *repairTable) untried(key string, now time.Time) (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := t.keys[strings.ToLower(key)]
	if k == nil || k.gaveUp {
		return time.Time{}, false
	}
	until := k.deferredUntil
	if !now.Before(until) {
		until = k.restoredUntil(now)
	}
	return until, !until.IsZero()
}

func (k *keyRepair) restoredUntil(now time.Time) time.Time {
	var earliest time.Time
	for provider := range k.restored {
		until := k.failedUntil[provider]
		if until.After(now) && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	return earliest
}

// reset forgets every failure recorded for key; a running repair stays.
func (t *repairTable) reset(key string) {
	key = strings.ToLower(key)
	t.disk.Lock()
	defer t.disk.Unlock()
	t.mu.Lock()
	if k := t.keys[key]; k != nil {
		k.failedUntil, k.restored = nil, nil
		k.gaveUp, k.deferredUntil = false, time.Time{}
		t.prune(key, k)
	}
	t.mu.Unlock()
	if _, onDisk := t.saved[key]; onDisk {
		delete(t.saved, key)
		t.rows.remove(cooldownRow{Kind: rowReinsertRefused, Key: key})
	}
}

func (t *repairTable) size() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.keys)
}

func (m *Manager) closeRepairCooldowns(ctx context.Context) error {
	<-ctx.Done()
	for _, child := range m.children {
		<-child.Done()
	}
	if err := m.fixer.repairs.close(); err != nil {
		m.logger.Warn().Err(err).Msg("Failed to close the re-insert cooldown store")
	}
	return nil
}
