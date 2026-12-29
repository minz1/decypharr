package library

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/pkg/library/link"
)

type owningAccount struct {
	locators []string
	polls    int
}

func listed(filesJSON string) func(outcome.PlacementContext) provider.PollResult {
	return func(placement outcome.PlacementContext) provider.PollResult {
		return provider.PollResult{Observation: outcome.Ready(placement), FilesJSON: filesJSON}
	}
}

func (o *owningAccount) Poll(_ context.Context, placement outcome.PlacementContext) provider.PollResult {
	held := o.locators[min(o.polls, len(o.locators)-1)]
	o.polls++
	filesJSON, err := provider.EncodeFiles([]provider.File{{Name: testFile, Path: testFile, Size: 10, Link: held}})
	if err != nil {
		return provider.PollResult{Observation: outcome.TransientError(placement, err.Error())}
	}
	return provider.PollResult{Observation: outcome.Ready(placement), FilesJSON: filesJSON}
}

func expired() *link.Error {
	return link.NewRefetchableError(errors.New("410"), "expired")
}

func TestARejectedLinkIsReplacedFromAFreshListing(t *testing.T) {
	t.Parallel()
	downloads := &fakeResolver{name: "rd", answer: readyAt("http://cdn")}
	links := linksOf(nil, downloads)
	owner := &owningAccount{locators: []string{"fresh-1", "fresh-2"}}
	links.owners["rd"] = owner
	entry := NewEntry(torrentItem("hash1", "Movie", "rd", "1"))
	get := func(want string, polls int) Link {
		t.Helper()
		got, err := links.Get(t.Context(), entry, fileOf(t, entry))
		if err != nil || got.URL != "http://cdn/"+want || owner.polls != polls {
			t.Fatalf("link %q, %v after %d listings, want %q after %d", got.URL, err, owner.polls, want, polls)
		}
		return got
	}
	first := get("locator-1", 0)
	links.Reject(first, expired())
	second := get("fresh-1", 1)
	links.Reject(first, expired())
	get("fresh-1", 1)
	links.Reject(second, expired())
	get("fresh-2", 2)
}

func TestTheOwningAccountListsAPlacementTheDownloadAccountCannotSee(t *testing.T) {
	t.Parallel()
	downloads := &fakeResolver{
		name: "tb", answer: readyAt("http://cdn"),
		poll: func(placement outcome.PlacementContext) provider.PollResult {
			return provider.PollResult{Observation: outcome.ConfirmedAbsent(placement, "another account's torrent")}
		},
	}
	links := linksOf(nil, downloads)
	owner := &owningAccount{locators: []string{"fresh"}}
	links.owners["tb"] = owner
	item := torrentItem("hash1", "Movie", "tb", "1")
	item.Placements[0].FilesJSON = ""
	entry := NewEntry(item)
	got, err := links.Get(t.Context(), entry, fileOf(t, entry))
	if err != nil || got.URL != "http://cdn/fresh" || owner.polls != 1 {
		t.Fatalf("link %q, %v after %d listings by the owner", got.URL, err, owner.polls)
	}
}

func TestARefusedStoredLocatorIsLookedUpAgain(t *testing.T) {
	t.Parallel()
	downloads := &fakeResolver{
		name: "rd", answer: func(placement outcome.PlacementContext, locator string) (string, outcome.Observation) {
			if locator != "fresh" {
				return "", outcome.ConfirmedAbsent(placement, "no such link")
			}
			return "http://cdn/fresh", outcome.Ready(placement)
		},
	}
	links := linksOf(nil, downloads)
	links.owners["rd"] = &owningAccount{locators: []string{"fresh"}}
	entry := NewEntry(torrentItem("hash1", "Movie", "rd", "1"))
	got, err := links.Get(t.Context(), entry, fileOf(t, entry))
	if err != nil || got.URL != "http://cdn/fresh" {
		t.Fatalf("link %q, %v", got.URL, err)
	}
	if asked := downloads.requests(); !slices.Equal(asked, []string{"locator-1", "fresh"}) {
		t.Fatalf("asked for %v", asked)
	}
}

func TestAnAccountProblemKeepsTheLocator(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	limited := &fakeResolver{name: "rd", answer: readyAt("http://limited")}
	spare := &fakeResolver{name: "rd", answer: readyAt("http://spare")}
	links := linksOf(func() time.Time { return now }, limited, spare)
	owner := &owningAccount{locators: []string{"fresh"}}
	links.owners["rd"] = owner
	entry := NewEntry(torrentItem("hash1", "Movie", "rd", "1"))
	first, err := links.Get(t.Context(), entry, fileOf(t, entry))
	if err != nil {
		t.Fatal(err)
	}
	links.Reject(first, link.NewAccountError(errors.New("traffic exhausted"), "bandwidth_exceeded"))
	second, err := links.Get(t.Context(), entry, fileOf(t, entry))
	if err != nil || second.URL != "http://spare/locator-1" || owner.polls != 0 {
		t.Fatalf("link %q, %v after %d listings", second.URL, err, owner.polls)
	}
	states := links.accountStates("rd")
	if len(states) != 2 {
		t.Fatalf("accountStates len = %d, want 2", len(states))
	}
	if !states[0].Disabled || states[0].InUse || states[0].LinksCount != 0 {
		t.Fatalf("states[0] = %+v, want disabled=true in_use=false links=0", states[0])
	}
	if states[1].Disabled || !states[1].InUse || states[1].LinksCount != 1 {
		t.Fatalf("states[1] = %+v, want disabled=false in_use=true links=1", states[1])
	}
}
