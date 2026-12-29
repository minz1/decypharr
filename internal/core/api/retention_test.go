package api_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/apitest"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func TestAReAddCannotEraseAFailureTheArrHasNotSeen(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	first := accepted(t, rig, torrentRequest("tv"))
	rig.RejectTorrent(t, first.ID, "infringing file")
	manual := torrentRequest("tv")
	manual.Manual = true
	for _, request := range []api.AddRequest{torrentRequest("tv"), manual} {
		if got := add(t, rig, request); got.Status != api.AddRefusedUnacknowledged || got.Detail == "" {
			t.Errorf("manual %v: status %d %q", request.Manual, got.Status, got.Detail)
		}
	}
	if phase := rig.Snapshot(t, first.ID).State.Phase; phase != grab.PhaseFailed {
		t.Errorf("the failed grab is %s", phase)
	}
	owed, err := rig.Store.ListIntents(context.Background(), store.OutboxFilter{
		Kinds: []grab.IntentKind{grab.IntentArrFail},
	})
	if err != nil || len(owed) != 1 || owed[0].State != store.IntentPending {
		t.Errorf("the arr failure is %+v, %v", owed, err)
	}
	if err = rig.Commander.Delete(context.Background(), first.ID, api.DeleteOptions{DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	if again := accepted(t, rig, torrentRequest("tv")); again.ID == first.ID {
		t.Error("the deleted grab was handed back")
	}
}

type interleaved struct {
	api.GrabStore

	before func()
}

func (s *interleaved) CommitTransition(
	ctx context.Context, params store.CommitTransitionParams,
) (store.Committed, error) {
	if run := s.before; run != nil {
		s.before = nil
		run()
	}
	return s.GrabStore.CommitTransition(ctx, params)
}

func commanderOver(t *testing.T, rig apitest.Rig, grabs api.GrabStore, stager api.Stager) *api.StoreCommander {
	t.Helper()
	commander, err := api.NewStoreCommander(api.CommanderConfig{
		Store: grabs, Profiles: rig.Profiles, DownloadRoot: apitest.Root, Stager: stager,
	})
	if err != nil {
		t.Fatal(err)
	}
	return commander
}

func TestAConditionalDeleteSparesAGrabRetriedMeanwhile(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	state := accepted(t, rig, nzbRequest("tv"))
	rig.FailNZB(t, state.ID, noVerdict(), "x")
	racing := &interleaved{GrabStore: rig.Store, before: func() {
		if retried, err := rig.Commander.Retry(context.Background(), state.ID); err != nil || !retried {
			t.Errorf("retry: %v, %v", retried, err)
		}
	}}
	commander := commanderOver(t, rig, racing, api.NewFileStager(rig.StageDir))
	err := commander.Delete(context.Background(), state.ID, api.DeleteOptions{OnlyPhase: grab.PhaseFailed})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := rig.Snapshot(t, state.ID)
	if snapshot.State.Phase != grab.PhaseQueued {
		t.Errorf("phase %s", snapshot.State.Phase)
	}
	if _, err = os.Stat(api.DecodePayload(snapshot).SourceFile); err != nil {
		t.Errorf("the retried grab lost its nzb: %v", err)
	}
}

func TestStagingNeverReplacesAFile(t *testing.T) {
	t.Parallel()
	stager := api.NewFileStager(t.TempDir())
	staged, err := stager.Stage("a.nzb", []byte("first"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stager.Stage("a.nzb", []byte("second")); !errors.Is(err, fs.ErrExist) {
		t.Errorf("a second stage: %v", err)
	}
	if content, readErr := os.ReadFile(staged); readErr != nil || string(content) != "first" {
		t.Errorf("content %q, %v", content, readErr)
	}
}

func TestACollidingIDKeepsTheLiveGrabsUpload(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	commander, err := api.NewStoreCommander(api.CommanderConfig{
		Store: rig.Store, Profiles: rig.Profiles, DownloadRoot: apitest.Root,
		Stager: api.NewFileStager(rig.StageDir), NewID: func() string { return "same" },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commander.Add(context.Background(), nzbRequest("tv")); err != nil {
		t.Fatal(err)
	}
	second := nzbRequest("tv")
	second.Source = []byte("other")
	if _, err = commander.Add(context.Background(), second); err == nil {
		t.Error("a colliding id was accepted")
	}
	content, err := os.ReadFile(filepath.Join(rig.StageDir, "same.nzb"))
	if err != nil || string(content) != apitest.NZB {
		t.Errorf("the live upload became %q, %v", content, err)
	}
}

type stubbornStager struct {
	api.Stager

	refusals int
}

func (s *stubbornStager) Discard(path string) error {
	if s.refusals > 0 {
		s.refusals--
		return errors.New("busy")
	}
	return s.Stager.Discard(path)
}

func TestARepeatedDeleteRemovesALeftoverUpload(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	stager := &stubbornStager{Stager: api.NewFileStager(rig.StageDir), refusals: 1}
	commander := commanderOver(t, rig, rig.Store, stager)
	added, err := commander.Add(context.Background(), nzbRequest("tv"))
	if err != nil {
		t.Fatal(err)
	}
	source := api.DecodePayload(added.Grab).SourceFile
	for attempt, left := range []bool{true, false} {
		if err = commander.Delete(context.Background(), added.Grab.State.ID, api.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, statErr := os.Stat(source); (statErr == nil) != left {
			t.Errorf("delete %d: the upload is there: %v", attempt, statErr)
		}
	}
}

func TestCleanOrphanPayloads(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	live, gone := accepted(t, rig, nzbRequest("tv")), accepted(t, rig, nzbRequest("tv"))
	leftover := api.DecodePayload(rig.Snapshot(t, gone.ID)).SourceFile
	rig.Apply(t, gone.ID, grab.DeleteRequested{At: rig.At(t, gone.ID)})
	now := time.Now()
	for name, age := range map[string]time.Duration{
		"stray.nzb": 2 * time.Hour, "stray.torrent": 2 * time.Hour, "young.nzb": 0, "notes.txt": 2 * time.Hour,
		live.ID + ".nzb": 2 * time.Hour, filepath.Base(leftover): 2 * time.Hour,
	} {
		path := filepath.Join(rig.StageDir, name)
		if _, err := os.Stat(path); err != nil {
			if err = os.WriteFile(path, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rig.Commander.CleanOrphanPayloads(context.Background(), 0, now); err == nil {
		t.Error("a zero minimum age was accepted")
	}
	removed, err := rig.Commander.CleanOrphanPayloads(context.Background(), time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(removed)
	want := []string{filepath.Base(leftover), "stray.nzb", "stray.torrent"}
	slices.Sort(want)
	if !slices.Equal(removed, want) {
		t.Errorf("removed %q, want %q", removed, want)
	}
	entries, err := os.ReadDir(rig.StageDir)
	if err != nil || len(entries) != 3 {
		t.Errorf("%d files left, %v", len(entries), err)
	}
}
