package service_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
	"github.com/sirrobot01/decypharr/pkg/service"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

func openSeedStore(t *testing.T, svcCfgPath string) *store.Store {
	t.Helper()
	held, err := store.Open(t.Context(), svcCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

func mustItem(t *testing.T, held *store.Store, id string) store.LibraryItemSnapshot {
	t.Helper()
	item, found, err := held.GetLibraryItem(t.Context(), id)
	if err != nil || !found {
		t.Fatalf("GetLibraryItem(%q) = %v, %v", id, found, err)
	}
	return item
}

func mustRecordHealth(t *testing.T, held *store.Store, health store.LibraryHealth) {
	t.Helper()
	if _, err := held.RecordLibraryHealth(t.Context(), health); err != nil {
		t.Fatal(err)
	}
}

func seedRepairHealthFixture(t *testing.T) *service.Service {
	t.Helper()
	cfg := servicetest.Config(t, nil)
	servicetest.Seed(t, cfg,
		librarytest.NZB("owned", "OwnedShow", librarytest.File("ep1.mkv", 10), librarytest.File("ep2.mkv", 20)),
		librarytest.NZB("pruned", "PrunedShow", librarytest.File("p1.mkv", 10), librarytest.File("p2.mkv", 20)),
		librarytest.NZB("manual", "ManualShow", librarytest.File("m1.mkv", 10), librarytest.File("m2.mkv", 20)),
		librarytest.NZB("legacy", "LegacyShow", librarytest.File("l1.mkv", 10), librarytest.File("l2.mkv", 20)),
		librarytest.NZB("healthy", "HealthyShow", librarytest.File("h1.mkv", 10)),
	)

	held := openSeedStore(t, service.DatabasePath(cfg.Get()))
	now := time.Now().UTC()
	future := now.Add(24 * time.Hour)

	ownedItem := mustItem(t, held, "owned")
	mustRecordHealth(t, held, store.LibraryHealth{
		ItemID: "owned", Bad: true,
		Broken:            []store.BrokenLibraryFile{{FileID: ownedItem.Files[0].ID, Reason: "articles missing"}},
		ExpectedUpdatedAt: ownedItem.UpdatedAt, UpdatedAt: now,
		Owed: []store.OutboxIntent{{
			Intent: grab.ReacquireLibraryFile(
				"sonarr", "usenet", "owned", ownedItem.Files[0].ID, "run-1", "articles missing",
			),
			CreatedAt: now, NextAttemptAt: future,
		}},
	})

	seedPrunedBroken(t, held, now)

	manualItem := mustItem(t, held, "manual")
	mustRecordHealth(t, held, store.LibraryHealth{
		ItemID: "manual", Bad: true,
		Broken:            []store.BrokenLibraryFile{{FileID: manualItem.Files[1].ID, Reason: "manual probe failed"}},
		ExpectedUpdatedAt: manualItem.UpdatedAt, UpdatedAt: now,
	})

	legacyItem := mustItem(t, held, "legacy")
	mustRecordHealth(t, held, store.LibraryHealth{
		ItemID: "legacy", Bad: true,
		Broken: []store.BrokenLibraryFile{
			{FileID: legacyItem.Files[0].ID},
			{FileID: legacyItem.Files[1].ID},
		},
		ExpectedUpdatedAt: legacyItem.UpdatedAt, UpdatedAt: now,
	})

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	return servicetest.On(t, cfg)
}

func seedPrunedBroken(t *testing.T, held *store.Store, now time.Time) {
	t.Helper()
	prunedItem := mustItem(t, held, "pruned")
	mustRecordHealth(t, held, store.LibraryHealth{
		ItemID: "pruned", Bad: true,
		Broken:            []store.BrokenLibraryFile{{FileID: prunedItem.Files[0].ID, Reason: "dead link"}},
		ExpectedUpdatedAt: prunedItem.UpdatedAt, UpdatedAt: now,
		Owed: []store.OutboxIntent{{
			Intent: grab.ReacquireLibraryFile(
				"sonarr", "usenet", "pruned", prunedItem.Files[0].ID, "run-1", "dead link",
			),
			CreatedAt: now.Add(-time.Hour), NextAttemptAt: now.Add(-time.Hour),
		}},
	})
	leased, err := held.LeaseDueIntents(t.Context(), now, 10)
	if err != nil || len(leased) != 1 {
		t.Fatalf("LeaseDueIntents = %d, %v; want 1", len(leased), err)
	}
	if _, _, err = held.AckIntent(t.Context(), leased[0].ID, now); err != nil {
		t.Fatal(err)
	}
	removed, err := held.PruneTerminalIntents(t.Context(), store.PruneIntentsParams{DoneBefore: now.Add(time.Second)})
	if err != nil || removed != 1 {
		t.Fatalf("PruneTerminalIntents = %d, %v; want 1", removed, err)
	}
}

func mustHealth(t *testing.T, svc *service.Service, name string) service.ItemHealth {
	t.Helper()
	got, err := svc.ItemHealth(t.Context(), name)
	if err != nil {
		t.Fatalf("ItemHealth(%q): %v", name, err)
	}
	return got
}

func TestItemHealthOwnedAndPrunedBrokenFiles(t *testing.T) {
	t.Parallel()
	svc := seedRepairHealthFixture(t)

	owned := mustHealth(t, svc, "OwnedShow")
	if owned.Status != service.HealthBroken || owned.BrokenCount != 1 || len(owned.BrokenFiles) != 1 {
		t.Fatalf("owned health = %+v, want 1 broken file", owned)
	}
	bf := owned.BrokenFiles[0]
	if bf.FileName != "ep1.mkv" || bf.Reason != "articles missing" || bf.Arr != "sonarr" ||
		bf.Delivery != store.IntentPending {
		t.Errorf("owned broken file = %+v", bf)
	}

	pruned := mustHealth(t, svc, "PrunedShow")
	if pruned.Status != service.HealthBroken || pruned.BrokenCount != 1 || len(pruned.BrokenFiles) != 1 {
		t.Fatalf("pruned health = %+v, want 1 broken file after intent pruning", pruned)
	}
	bf = pruned.BrokenFiles[0]
	if bf.FileName != "p1.mkv" || bf.Reason != "dead link" || bf.Delivery != "" {
		t.Errorf("pruned broken file = %+v", bf)
	}
}

func TestItemHealthManualLegacyAndHealthyItems(t *testing.T) {
	t.Parallel()
	svc := seedRepairHealthFixture(t)

	manual := mustHealth(t, svc, "ManualShow")
	if manual.Status != service.HealthBroken || manual.BrokenCount != 1 || len(manual.BrokenFiles) != 1 {
		t.Fatalf("manual health = %+v, want 1 broken file", manual)
	}
	bf := manual.BrokenFiles[0]
	if bf.FileName != "m2.mkv" || bf.Reason != "manual probe failed" || bf.Delivery != "" {
		t.Errorf("manual broken file = %+v", bf)
	}

	legacy := mustHealth(t, svc, "LegacyShow")
	if legacy.Status != service.HealthBroken || legacy.BrokenCount != 2 || len(legacy.BrokenFiles) != 2 {
		t.Fatalf("legacy health = %+v, want status=broken and broken_count=2", legacy)
	}
	if legacy.FailureReason != "marked broken" {
		t.Errorf("legacy failure reason = %q, want %q", legacy.FailureReason, "marked broken")
	}

	healthy := mustHealth(t, svc, "HealthyShow")
	if healthy.Status != service.HealthHealthy || healthy.BrokenCount != 0 || len(healthy.BrokenFiles) != 0 {
		t.Errorf("healthy = %+v, want healthy with 0 broken files", healthy)
	}
}

func TestHealthFiltersBrokenAndHealthyItems(t *testing.T) {
	t.Parallel()
	svc := seedRepairHealthFixture(t)

	brokenList, err := svc.Health(t.Context(), service.HealthBroken)
	if err != nil || len(brokenList) != 4 {
		t.Fatalf("Health(broken) = %d items, %v; want 4", len(brokenList), err)
	}
	healthyList, err := svc.Health(t.Context(), service.HealthHealthy)
	if err != nil || len(healthyList) != 1 {
		t.Fatalf("Health(healthy) = %d items, %v; want 1", len(healthyList), err)
	}
}

func TestItemHealthDoesNotReportRecoveredFileAsBroken(t *testing.T) {
	t.Parallel()
	cfg := servicetest.Config(t, nil)
	servicetest.Seed(t, cfg, librarytest.NZB(
		"partial", "PartialShow", librarytest.File("a.mkv", 10), librarytest.File("b.mkv", 20),
	))

	held := openSeedStore(t, service.DatabasePath(cfg.Get()))
	now := time.Now().UTC()
	future := now.Add(24 * time.Hour)

	// Step 1: file A breaks while file B stays healthy.
	item := mustItem(t, held, "partial")
	mustRecordHealth(t, held, store.LibraryHealth{
		ItemID: "partial", Bad: true,
		Broken:            []store.BrokenLibraryFile{{FileID: item.Files[0].ID, Reason: "articles missing"}},
		ExpectedUpdatedAt: item.UpdatedAt, UpdatedAt: now,
		Owed: []store.OutboxIntent{{
			Intent: grab.ReacquireLibraryFile(
				"sonarr", "usenet", "partial", item.Files[0].ID, "run-1", "articles missing",
			),
			CreatedAt: now, NextAttemptAt: future,
		}},
	})

	// Step 2: repair sees file A healthy and file B inconclusive -> item.Bad stays true, A clears broken.
	item = mustItem(t, held, "partial")
	mustRecordHealth(t, held, store.LibraryHealth{
		ItemID: "partial", Bad: true,
		Healthy:           []string{item.Files[0].ID},
		ExpectedUpdatedAt: item.UpdatedAt, UpdatedAt: now.Add(time.Second),
	})
	item = mustItem(t, held, "partial")
	if !item.Bad || item.Files[0].Broken || item.Files[1].Broken {
		t.Fatalf("store state after partial recovery: bad=%v files=%+v", item.Bad, item.Files)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	svc := servicetest.On(t, cfg)
	health := mustHealth(t, svc, "PartialShow")
	if health.Status != service.HealthBroken {
		t.Fatalf("status = %q, want %q", health.Status, service.HealthBroken)
	}
	if health.BrokenCount != 0 || len(health.BrokenFiles) != 0 {
		t.Fatalf("recovered file falsely reported broken: %+v", health)
	}
}

func TestItemHealthMigratedV3LegacyBadItem(t *testing.T) {
	t.Parallel()
	cfg := servicetest.Config(t, nil)
	dbPath := service.DatabasePath(cfg.Get())

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		store.Schema(),
		"ALTER TABLE library_files DROP COLUMN broken",
		"ALTER TABLE library_files DROP COLUMN broken_reason",
		"ALTER TABLE library_files DROP COLUMN reacquire_requested_at_ns",
		fmt.Sprintf("PRAGMA application_id = %d", store.ApplicationID),
		"PRAGMA user_version = 3",
		`INSERT INTO library_items (
			id, protocol, name, category, mount_path, nzb_meta_id, bad, created_at_ns, updated_at_ns
		) VALUES ('legacy-v3', 'nzb', 'LegacyV3', 'sonarr', '/mnt/LegacyV3', 'm-legacy', 1, 100, 100)`,
		`INSERT INTO library_files (file_id, item_id, name, rel_path, size_bytes, deleted) VALUES
			('lv3-1', 'legacy-v3', 'e1.mkv', 'e1.mkv', 10, 0),
			('lv3-2', 'legacy-v3', 'e2.mkv', 'e2.mkv', 20, 0),
			('lv3-del', 'legacy-v3', 'e3.mkv', 'e3.mkv', 5, 1)`,
	} {
		if _, err = raw.ExecContext(t.Context(), stmt); err != nil {
			_ = raw.Close()
			t.Fatalf("seed v3 statement: %v", err)
		}
	}
	if err = raw.Close(); err != nil {
		t.Fatal(err)
	}

	svc := servicetest.On(t, cfg)
	health := mustHealth(t, svc, "LegacyV3")
	if health.Status != service.HealthBroken || health.BrokenCount != 2 || len(health.BrokenFiles) != 2 {
		t.Fatalf("migrated v3 legacy health = %+v, want status=broken and broken_count=2", health)
	}
	if health.FailureReason != "marked broken" {
		t.Errorf("migrated v3 failure reason = %q, want %q", health.FailureReason, "marked broken")
	}
	item, found, err := svc.Runtime.LibraryItem(t.Context(), "legacy-v3")
	if err != nil || !found {
		t.Fatalf("LibraryItem = %v, %v", found, err)
	}
	for _, f := range item.Files {
		wantBroken := !f.Deleted
		if f.Broken != wantBroken || !f.ReacquireRequestedAt.IsZero() {
			t.Errorf("file %s (deleted=%v): broken=%v reqAt=%v", f.Name, f.Deleted, f.Broken, f.ReacquireRequestedAt)
		}
	}
}
