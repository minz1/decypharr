package servicetest

import (
	"cmp"
	"context"
	"os"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/service"
)

const (
	stopTimeout     = 30 * time.Second
	downloadDirMode = 0o750
)

func Config(tb testing.TB, edit func(*config.Config)) *config.Store {
	tb.Helper()
	cfg, err := config.Load(tb.TempDir(), config.MapEnv(nil))
	if err != nil {
		tb.Fatal(err)
	}
	if edit != nil {
		edit(cfg)
	}
	return config.NewStore(cfg)
}

func opened(tb testing.TB, cfg *config.Store) *store.Store {
	tb.Helper()
	held, err := store.Open(tb.Context(), service.DatabasePath(cfg.Get()))
	if err != nil {
		tb.Fatal(err)
	}
	return held
}

func closed(tb testing.TB, held *store.Store) {
	tb.Helper()
	if err := held.Close(); err != nil {
		tb.Fatal(err)
	}
}

func Seed(tb testing.TB, cfg *config.Store, items ...store.LibraryItemSnapshot) {
	tb.Helper()
	held := opened(tb, cfg)
	defer closed(tb, held)
	for _, item := range items {
		if _, err := held.PublishLibraryItem(tb.Context(), Params(item)); err != nil {
			tb.Fatal(err)
		}
	}
}

func MarkBroken(tb testing.TB, cfg *config.Store, itemID, arr, reason string) {
	tb.Helper()
	held := opened(tb, cfg)
	defer closed(tb, held)
	item, found, err := held.GetLibraryItem(tb.Context(), itemID)
	if err != nil || !found {
		tb.Fatalf("library item %s: found %t, %v", itemID, found, err)
	}
	now := time.Now()
	health := store.LibraryHealth{ItemID: itemID, Bad: true, ExpectedUpdatedAt: item.UpdatedAt, UpdatedAt: now}
	for _, file := range item.Files {
		health.Owed = append(health.Owed, store.OutboxIntent{
			Intent: grab.Intent{
				Kind: grab.IntentArrReacquire, Occurrence: "test", ItemID: itemID, FileID: file.ID, Arr: arr,
				Reason: reason,
			},
			CreatedAt: now, NextAttemptAt: now.Add(time.Hour),
		})
	}
	if _, err = held.RecordLibraryHealth(tb.Context(), health); err != nil {
		tb.Fatal(err)
	}
}

func Params(item store.LibraryItemSnapshot) store.PublishLibraryItemParams {
	files := make([]store.LibraryFile, 0, len(item.Files))
	for _, file := range item.Files {
		files = append(files, file.LibraryFile)
	}
	out := store.PublishLibraryItemParams{
		ID:          item.ID,
		Protocol:    item.Protocol,
		Name:        item.Name,
		Category:    cmp.Or(item.Category, "sonarr"),
		MountPath:   item.MountPath,
		Active:      item.Active,
		NZBMetaID:   item.NZBMetaID,
		Files:       files,
		PublishedAt: item.CreatedAt,
	}
	if item.Protocol == grab.ProtocolTorrent {
		out.Placements = []store.LibraryPlacement{{Key: item.Active, FilesJSON: "[]", DownloadedAt: item.CreatedAt}}
	}
	return out
}

func New(tb testing.TB, edit func(*config.Config), items ...store.LibraryItemSnapshot) *service.Service {
	tb.Helper()
	cfg := Config(tb, edit)
	if len(items) > 0 {
		Seed(tb, cfg, items...)
	}
	return On(tb, cfg)
}

func On(tb testing.TB, cfg *config.Store) *service.Service {
	tb.Helper()
	if err := os.MkdirAll(cfg.Get().DownloadFolder, downloadDirMode); err != nil {
		tb.Fatal(err)
	}
	root := task.NewRoot(context.WithoutCancel(tb.Context()), "test", zerolog.Nop())
	tb.Cleanup(func() {
		ctx, cancel := task.Detached(tb.Context(), stopTimeout)
		defer cancel()
		if err := root.Stop(ctx); err != nil {
			tb.Error(err)
		}
	})
	started, err := service.Start(root.Child("service"), cfg, logger.Discard())
	if err != nil {
		tb.Fatal(err)
	}
	return started
}

func SeedGrab(tb testing.TB, cfg *config.Store, params grab.NewParams, events ...grab.Event) grab.State {
	tb.Helper()
	held := opened(tb, cfg)
	defer closed(tb, held)
	return replay(tb, held, admit(tb, cfg, held, params, "{}"), events...)
}

func SeedTorrent(tb testing.TB, cfg *config.Store, params grab.NewParams, provider, payload string) grab.State {
	tb.Helper()
	held := opened(tb, cfg)
	defer closed(tb, held)
	at := params.At
	st := replay(tb, held, admit(tb, cfg, held, params, payload), grab.SubmitStarted{At: at})
	attached, err := held.AttachPlacement(tb.Context(), store.AttachPlacementParams{
		From: st, Provider: provider, AccountID: provider, ProviderTorrentID: "1", ProviderPhase: grab.ProviderReady,
		AddedAt: at, At: at, FilesJSON: "[]",
	})
	if err != nil {
		tb.Fatal(err)
	}
	ready := outcome.Ready(outcome.PlacementContext{Provider: provider, AccountID: provider, ProviderTorrentID: "1"})
	return replay(tb, held, attached.Grab.State,
		grab.ProviderObserved{Placement: attached.Placement, Observation: ready, At: at}, grab.ActionCompleted{At: at})
}

func admit(
	tb testing.TB, cfg *config.Store, held *store.Store, params grab.NewParams, payload string,
) grab.State {
	tb.Helper()
	registry, err := cfg.Get().Registry()
	if err != nil {
		tb.Fatal(err)
	}
	owner, known := registry.ByCategory(cmp.Or(params.Admission.Category, "sonarr"))
	if !known {
		tb.Fatalf("no profile takes the category %q", params.Admission.Category)
	}
	if params.At.IsZero() {
		params.At = time.Now().Add(-time.Minute)
	}
	params.Admission, err = owner.Admit(profile.AdmissionRequest{
		DownloadRoot: tb.TempDir(), GrabID: params.ID, DownloadAction: profile.ActionNone,
	})
	if err != nil {
		tb.Fatal(err)
	}
	st, err := grab.New(params)
	if err != nil {
		tb.Fatal(err)
	}
	if _, err = held.CreateGrab(tb.Context(), st, payload); err != nil {
		tb.Fatal(err)
	}
	return st
}

func replay(tb testing.TB, held *store.Store, st grab.State, events ...grab.Event) grab.State {
	tb.Helper()
	for _, event := range events {
		next, intents, err := grab.Transition(st, event)
		if err != nil {
			tb.Fatal(err)
		}
		committed, err := held.CommitTransition(tb.Context(), store.CommitTransitionParams{
			From: st, Next: next, Intents: intents, At: next.UpdatedAt,
		})
		if err != nil {
			tb.Fatal(err)
		}
		st = committed.Grab.State
	}
	return st
}
