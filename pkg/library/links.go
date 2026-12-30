package library

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/flight"
	"github.com/sirrobot01/decypharr/pkg/library/link"
)

const (
	defaultLinkLifetime = 72 * time.Hour
	accountRest         = time.Hour
	maxHeldLinks        = 8192
	// linkResolveTimeout bounds one shared link-resolution flight (poll and
	// unrestrict) so a hung provider call cannot strand the flight key after
	// its callers time out.
	linkResolveTimeout = sessionRefreshTimeout
)

type LinkAccount struct {
	Owner       PlacementOwner
	Client      provider.Client
	Lifetime    time.Duration
	BillsRanges bool
}

type LinkResolver interface {
	Provider() string
	ResolveLink(ctx context.Context, placement outcome.PlacementContext, fileLink string) (string, outcome.Observation)
}

type PlacementOwner interface {
	Poll(ctx context.Context, placement outcome.PlacementContext) provider.PollResult
}

type locator struct {
	value string
	stale bool
}

type linkAccount struct {
	client      LinkResolver
	lifetime    time.Duration
	billsRanges bool
	restsUntil  time.Time
}

type Link struct {
	URL         string
	Provider    string
	BillsRanges bool

	key     string
	locator string
	account *linkAccount
	expires time.Time
}

type Links struct {
	now     func() time.Time
	log     zerolog.Logger
	flights flight.Group[Link]

	mu       sync.Mutex
	accounts map[string][]*linkAccount
	owners   map[string]PlacementOwner
	held     map[string]Link
	locators map[string]locator
}

func NewLinks(accounts []LinkAccount, now func() time.Time, log zerolog.Logger) *Links {
	if now == nil {
		now = time.Now
	}
	l := &Links{
		now: now, log: log, accounts: map[string][]*linkAccount{}, owners: map[string]PlacementOwner{},
		held: map[string]Link{}, locators: map[string]locator{},
	}
	for _, account := range accounts {
		lifetime := account.Lifetime
		if lifetime <= 0 {
			lifetime = defaultLinkLifetime
		}
		name := account.Client.Provider()
		if l.owners[name] == nil {
			l.owners[name] = account.Client
		}
		if account.Owner != nil {
			l.owners[name] = account.Owner
		}
		l.accounts[name] = append(l.accounts[name], &linkAccount{
			client: account.Client, lifetime: lifetime, billsRanges: account.BillsRanges,
		})
	}
	return l
}

func (l *Links) Get(ctx context.Context, entry *Entry, file store.LibraryFileSnapshot) (Link, error) {
	key := strings.Join([]string{
		entry.ID, file.ID, entry.Active.Bucket(), entry.Active.ProviderTorrentID,
	}, "\x00")
	if known, found := l.known(key); found {
		return known, nil
	}
	resolved, _, err := l.flights.Do(ctx, key, func(ctx context.Context) (Link, error) {
		if known, found := l.known(key); found {
			return known, nil
		}
		resolveCtx, cancel := context.WithTimeout(ctx, linkResolveTimeout)
		defer cancel()
		return l.resolve(resolveCtx, key, entry, file)
	})
	return resolved, err
}

func (l *Links) Reject(bad Link, cause *link.Error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	current, held := l.held[bad.key]
	if held && current.URL == bad.URL {
		delete(l.held, bad.key)
	}
	if cause != nil && cause.ShouldDisableAccount() {
		if bad.account != nil {
			l.restLocked(bad.account, cause.Code)
		}
		return
	}
	if known, polled := l.locators[bad.key]; !held || current.URL == bad.URL {
		if !polled || known.value == bad.locator {
			l.noteLocked(bad.key, locator{value: bad.locator, stale: true})
		}
	}
}

func (l *Links) noteLocked(key string, noted locator) {
	if len(l.locators) >= maxHeldLinks {
		clear(l.locators)
	}
	l.locators[key] = noted
}

func (l *Links) stored(key string, entry *Entry, file store.LibraryFileSnapshot) string {
	l.mu.Lock()
	known, noted := l.locators[key]
	l.mu.Unlock()
	if noted {
		if known.stale {
			return ""
		}
		return known.value
	}
	for _, held := range entry.Placements {
		if held.Key == entry.Active {
			if found := locatorIn(held.FilesJSON, entry, file); found != "" {
				return found
			}
		}
	}
	return ""
}

func (l *Links) polled(
	ctx context.Context, key string, entry *Entry, file store.LibraryFileSnapshot,
) (string, error) {
	seen := l.owners[entry.Active.Provider].Poll(ctx, entry.placement())
	if seen.Observation.Kind() != outcome.ObsReady {
		return "", refusal(seen.Observation)
	}
	found := locatorIn(seen.FilesJSON, entry, file)
	if found == "" {
		return "", link.NewPermanentError(link.ErrFileNotAvailable, "file_not_available")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.noteLocked(key, locator{value: found})
	return found, nil
}

func (l *Links) restLocked(account *linkAccount, reason string) {
	account.restsUntil = l.now().Add(accountRest)
	for key, known := range l.held {
		if known.account == account {
			delete(l.held, key)
		}
	}
	l.log.Warn().Str("debrid", account.client.Provider()).Str("reason", reason).Dur("rest", accountRest).
		Msg("A debrid account is not asked for links for a while")
}

func (l *Links) known(key string) (Link, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	known, found := l.held[key]
	if found && l.now().Before(known.expires) {
		return known, true
	}
	delete(l.held, key)
	return Link{}, false
}

func (l *Links) remember(resolved Link) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.held) >= maxHeldLinks {
		clear(l.held)
	}
	l.held[resolved.key] = resolved
}

func (l *Links) awake(providerName string) ([]*linkAccount, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	configured := l.accounts[providerName]
	var out []*linkAccount
	for _, account := range configured {
		if !l.now().Before(account.restsUntil) {
			out = append(out, account)
		}
	}
	return out, len(configured) > 0
}

func (l *Links) resolve(
	ctx context.Context, key string, entry *Entry, file store.LibraryFileSnapshot,
) (Link, error) {
	accounts, configured := l.awake(entry.Active.Provider)
	switch {
	case !configured:
		return Link{}, link.NewPermanentError(link.ErrClientNotFound, "client_not_found")
	case len(accounts) == 0:
		return Link{}, link.NewRetryableError(link.ErrNoActiveAccount, "no_active_account")
	}
	address := l.stored(key, entry, file)
	if address != "" {
		resolved, seen, err := l.ask(ctx, key, entry, address, accounts)
		if err == nil || !locatorRefused(seen) {
			return resolved, err
		}
	}
	fresh, err := l.polled(ctx, key, entry, file)
	if err != nil {
		return Link{}, err
	}
	resolved, _, err := l.ask(ctx, key, entry, fresh, accounts)
	return resolved, err
}

func locatorRefused(seen outcome.Observation) bool {
	kind := seen.Kind()
	return kind == outcome.ObsConfirmedAbsent || kind == outcome.ObsProviderRejected || kind == outcome.ObsInvalid
}

func (l *Links) ask(
	ctx context.Context, key string, entry *Entry, address string, accounts []*linkAccount,
) (Link, outcome.Observation, error) {
	var last outcome.Observation
	for _, account := range accounts {
		url, seen := account.client.ResolveLink(ctx, entry.placement(), address)
		if seen.Kind() == outcome.ObsReady && url != "" {
			resolved := Link{
				URL: url, Provider: entry.Active.Provider, BillsRanges: account.billsRanges, key: key, locator: address,
				account: account, expires: l.now().Add(account.lifetime),
			}
			l.remember(resolved)
			return resolved, seen, nil
		}
		last = seen
		if seen.Kind() != outcome.ObsAccountError {
			break
		}
		l.mu.Lock()
		l.restLocked(account, seen.Reason())
		l.mu.Unlock()
	}
	return Link{}, last, refusal(last)
}

func (e *Entry) placement() outcome.PlacementContext {
	added := e.CreatedAt
	for _, held := range e.Placements {
		if held.Key == e.Active && !held.DownloadedAt.IsZero() {
			added = held.DownloadedAt
		}
	}
	return outcome.PlacementContext{
		Provider: e.Active.Provider, AccountID: e.Active.AccountID, ProviderTorrentID: e.Active.ProviderTorrentID,
		AddedAt: added,
	}
}

func locatorIn(filesJSON string, entry *Entry, file store.LibraryFileSnapshot) string {
	matched, err := runtime.MatchFiles(filesJSON, entry.LiveFiles())
	if err != nil {
		return ""
	}
	return matched[file.ID].Link
}

func refusal(seen outcome.Observation) error {
	reason := fmt.Errorf("%s: %s", seen, seen.Reason())
	switch seen.Kind() {
	case outcome.ObsAccountError:
		return link.NewRetryableError(errors.Join(link.ErrNoActiveAccount, reason), "account")
	case outcome.ObsThrottled:
		return link.NewLinkError(reason, link.CategoryThrottled, "throttled")
	case outcome.ObsConfirmedAbsent, outcome.ObsProviderRejected:
		return link.NewPermanentError(errors.Join(link.ErrLinkNotFound, reason), "link_not_found")
	case outcome.ObsInvalid, outcome.ObsQueued, outcome.ObsDownloading, outcome.ObsFinalizingNoLinks, outcome.ObsReady,
		outcome.ObsNotYetVisible, outcome.ObsTransientError:
	}
	return link.NewRetryableError(reason, "provider")
}

func (l *Links) count(provider string) int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	total := 0
	for _, known := range l.held {
		if known.Provider == provider && l.now().Before(known.expires) {
			total++
		}
	}
	return total
}

func (l *Links) sample(provider string) (string, bool) {
	if l == nil {
		return "", false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for _, known := range l.held {
		if known.Provider == provider && known.URL != "" && now.Before(known.expires) {
			return known.URL, true
		}
	}
	return "", false
}

// AccountState summarizes one configured download account's live cooldown and cached link count.
type AccountState struct {
	Disabled   bool
	InUse      bool
	LinksCount int
}

func (l *Links) accountStates(provider string) []AccountState {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	accounts := l.accounts[provider]
	if len(accounts) == 0 {
		return nil
	}
	now := l.now()
	counts := make(map[*linkAccount]int, len(accounts))
	for _, known := range l.held {
		if known.Provider == provider && now.Before(known.expires) && known.account != nil {
			counts[known.account]++
		}
	}
	out := make([]AccountState, len(accounts))
	assignedActive := false
	for i, account := range accounts {
		disabled := now.Before(account.restsUntil)
		inUse := !disabled && !assignedActive
		if inUse {
			assignedActive = true
		}
		out[i] = AccountState{
			Disabled:   disabled,
			InUse:      inUse,
			LinksCount: counts[account],
		}
	}
	return out
}

func (l *Library) ActiveLinks(provider string) int { return l.config.Links.count(provider) }

func (l *Library) SampleLink(provider string) (string, bool) {
	if l == nil {
		return "", false
	}
	return l.config.Links.sample(provider)
}

func (l *Library) AccountStates(provider string) []AccountState {
	if l == nil {
		return nil
	}
	return l.config.Links.accountStates(provider)
}
