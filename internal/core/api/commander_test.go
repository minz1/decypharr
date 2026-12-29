package api_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/apitest"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func torrentRequest(category string) api.AddRequest {
	return api.AddRequest{
		Protocol: grab.ProtocolTorrent, Category: category, ReleaseName: "Show.S01E01",
		InfoHash: apitest.Hash, Magnet: apitest.Magnet,
	}
}

func nzbRequest(category string) api.AddRequest {
	return api.AddRequest{
		Protocol: grab.ProtocolNZB, Category: category, ReleaseName: "Show.S01E01", Source: []byte(apitest.NZB),
		Size: 2 << 20, Password: " p&w ",
	}
}

func add(t *testing.T, rig apitest.Rig, request api.AddRequest) api.AddResult {
	t.Helper()
	result, err := rig.Commander.Add(context.Background(), request)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	return result
}

func accepted(t *testing.T, rig apitest.Rig, request api.AddRequest) grab.State {
	t.Helper()
	result := add(t, rig, request)
	if result.Status != api.AddAccepted {
		t.Fatalf("add: status %d, %s", result.Status, result.Detail)
	}
	return result.Grab.State
}

func TestAddFreezesTheProfileAtAdmission(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	tests := []struct {
		name     string
		category string
		action   profile.DownloadAction
		uncached *bool
		manual   bool
		want     profile.DownloadAction
		wantUn   bool
		owner    string
	}{
		{name: "profile defaults", category: "tv", want: profile.ActionSymlink, wantUn: true, owner: "sonarr"},
		{name: "category folds case", category: "TV", want: profile.ActionSymlink, wantUn: true, owner: "sonarr"},
		{name: "no arr", category: "books", want: profile.ActionDownload},
		{
			name: "request wins", category: "tv", action: profile.ActionDownload, uncached: &no,
			want: profile.ActionDownload, owner: "sonarr",
		},
		{name: "uncached on", category: "books", uncached: &yes, want: profile.ActionDownload, wantUn: true},
		{name: "manual has no owner", category: "tv", manual: true, want: profile.ActionSymlink, wantUn: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			request := nzbRequest(test.category)
			request.DownloadAction, request.DownloadUncached = test.action, test.uncached
			request.Manual = test.manual
			admission := accepted(t, apitest.NewRig(t), request).Admission
			if admission.DownloadAction != test.want || admission.DownloadUncached != test.wantUn {
				t.Errorf("action %q uncached %v", admission.DownloadAction, admission.DownloadUncached)
			}
			if admission.OwningArr != test.owner {
				t.Errorf("owning arr %q, want %q", admission.OwningArr, test.owner)
			}
		})
	}
}

func TestAddIsolatesEveryGrabDirectory(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	first := accepted(t, rig, nzbRequest("tv"))
	second := accepted(t, rig, nzbRequest("tv"))
	if first.Admission.DownloadDir != filepath.Join(apitest.Root, "tv", first.ID) {
		t.Errorf("directory %q", first.Admission.DownloadDir)
	}
	if first.Admission.DownloadDir == second.Admission.DownloadDir {
		t.Errorf("two grabs share %q", first.Admission.DownloadDir)
	}
}

func TestAddNZBStagesTheUploadAndKeysByGrabID(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	state := accepted(t, rig, nzbRequest("tv"))
	if state.LookupKey != state.ID {
		t.Errorf("lookup key %q, want the grab id %q", state.LookupKey, state.ID)
	}
	payload := api.DecodePayload(rig.Snapshot(t, state.ID))
	if payload.SourceFile != filepath.Join(rig.StageDir, state.ID+".nzb") {
		t.Errorf("source file %q", payload.SourceFile)
	}
	staged, err := os.ReadFile(payload.SourceFile)
	if err != nil || string(staged) != apitest.NZB {
		t.Errorf("staged %q, %v", staged, err)
	}
	if payload.ArchivePassword != " p&w " || payload.Size != 2<<20 {
		t.Errorf("payload %+v", payload)
	}
	if rig.Woken.Load() != 1 {
		t.Errorf("woken %d times", rig.Woken.Load())
	}
}

func TestAddRefuses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		request api.AddRequest
		mutate  func(*api.AddRequest)
		want    api.AddStatus
	}{
		{name: "unknown category", request: nzbRequest("music"), want: api.AddRefusedCategory},
		{name: "empty category", request: nzbRequest(""), want: api.AddRefusedCategory},
		{name: "traversal", request: nzbRequest("../tv"), want: api.AddRefusedCategory},
		{name: "wildcard", request: nzbRequest("*"), want: api.AddRefusedCategory},
		{
			name: "no protocol", request: nzbRequest("tv"), want: api.AddRefusedContent,
			mutate: func(r *api.AddRequest) { r.Protocol = "" },
		},
		{
			name: "no name", request: nzbRequest("tv"), want: api.AddRefusedContent,
			mutate: func(r *api.AddRequest) { r.ReleaseName = " " },
		},
		{
			name: "bad action", request: nzbRequest("tv"), want: api.AddRefusedContent,
			mutate: func(r *api.AddRequest) { r.DownloadAction = "move" },
		},
		{
			name: "empty nzb", request: nzbRequest("tv"), want: api.AddRefusedContent,
			mutate: func(r *api.AddRequest) { r.Source = nil },
		},
		{
			name: "short hash", request: torrentRequest("tv"), want: api.AddRefusedContent,
			mutate: func(r *api.AddRequest) { r.InfoHash = "abcd" },
		},
		{
			name: "zero hash", request: torrentRequest("tv"), want: api.AddRefusedContent,
			mutate: func(r *api.AddRequest) { r.InfoHash = "0000000000000000000000000000000000000000" },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			rig := apitest.NewRig(t)
			if test.mutate != nil {
				test.mutate(&test.request)
			}
			result := add(t, rig, test.request)
			if result.Status != test.want || result.Detail == "" {
				t.Errorf("status %d %q, want %d", result.Status, result.Detail, test.want)
			}
			entries, err := os.ReadDir(rig.StageDir)
			if err != nil || len(entries) != 0 || rig.Woken.Load() != 0 {
				t.Errorf("a refused add left %d files, woke %d, %v", len(entries), rig.Woken.Load(), err)
			}
		})
	}
}

func TestAddKeepsOneGrabPerTorrent(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	first := accepted(t, rig, torrentRequest("books"))
	if first.LookupKey != apitest.Hash {
		t.Errorf("lookup key %q", first.LookupKey)
	}
	if again := accepted(t, rig, torrentRequest("BOOKS")); again.ID != first.ID {
		t.Errorf("a repeated add made %s beside %s", again.ID, first.ID)
	}
	if other := add(t, rig, torrentRequest("tv")); other.Status != api.AddRefusedDuplicate {
		t.Errorf("another category: status %d", other.Status)
	}
	rig.RejectTorrent(t, first.ID, "infringing file")
	replacement := accepted(t, rig, torrentRequest("books"))
	if replacement.ID == first.ID {
		t.Fatal("a failed grab was handed back instead of being replaced")
	}
	if phase := rig.Snapshot(t, first.ID).State.Phase; phase != grab.PhaseDeleting {
		t.Errorf("the replaced grab is %s", phase)
	}
}

func TestDeleteRetiresTheGrabAndItsUpload(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	state := accepted(t, rig, nzbRequest("tv"))
	source := api.DecodePayload(rig.Snapshot(t, state.ID)).SourceFile
	for range 2 {
		if err := rig.Commander.Delete(context.Background(), state.ID, api.DeleteOptions{}); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	if phase := rig.Snapshot(t, state.ID).State.Phase; phase != grab.PhaseDeleting {
		t.Errorf("phase %s", phase)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Errorf("the staged upload survived: %v", err)
	}
	if rig.Woken.Load() != 2 {
		t.Errorf("woken %d times, want once for the add and once for the delete", rig.Woken.Load())
	}
	if err := rig.Commander.Delete(context.Background(), "missing", api.DeleteOptions{}); err != nil {
		t.Errorf("deleting an unknown grab: %v", err)
	}
}

func TestRetryOnlyReopensAFailedGrab(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	state := accepted(t, rig, nzbRequest("books"))
	if retried, err := rig.Commander.Retry(context.Background(), state.ID); err != nil || retried {
		t.Errorf("retry of a queued grab: %v, %v", retried, err)
	}
	rig.FailNZB(t, state.ID, noVerdict(), "broken")
	if retried, err := rig.Commander.Retry(context.Background(), state.ID); err != nil || !retried {
		t.Errorf("retry of a failed grab: %v, %v", retried, err)
	}
	if phase := rig.Snapshot(t, state.ID).State.Phase; phase != grab.PhaseQueued {
		t.Errorf("phase %s", phase)
	}
}

func TestNewStoreCommanderNeedsItsParts(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	for name, config := range map[string]api.CommanderConfig{
		"no store":      {Stager: api.NewFileStager("/s"), DownloadRoot: apitest.Root},
		"no stager":     {Store: rig.Store, DownloadRoot: apitest.Root},
		"relative root": {Store: rig.Store, Stager: api.NewFileStager("/s"), DownloadRoot: "downloads"},
	} {
		if _, err := api.NewStoreCommander(config); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestFileStagerStaysInItsDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stager := api.NewFileStager(filepath.Join(dir, "staged"))
	for _, name := range []string{"../escape", "a/b", "..", ""} {
		if _, err := stager.Stage(name, []byte("x")); err == nil {
			t.Errorf("staged %q", name)
		}
	}
	if _, err := api.NewFileStager("relative").Stage("a", nil); err == nil {
		t.Error("staged into a relative directory")
	}
	outside := filepath.Join(dir, "keep")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stager.Discard(outside); err == nil {
		t.Error("discarded a file outside the staging directory")
	}
	staged, err := stager.Stage("a.nzb", []byte("body"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = stager.Discard(staged); err != nil {
			t.Errorf("discard: %v", err)
		}
	}
}

type refusingStore struct{ api.GrabStore }

func (refusingStore) CreateGrab(context.Context, grab.State, string) (store.GrabSnapshot, error) {
	return store.GrabSnapshot{}, errors.New("disk full")
}

func TestAFailedInsertLeavesNoStagedUpload(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	commander, err := api.NewStoreCommander(api.CommanderConfig{
		Store: refusingStore{rig.Store}, Profiles: rig.Profiles, DownloadRoot: apitest.Root,
		Stager: api.NewFileStager(rig.StageDir),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commander.Add(context.Background(), nzbRequest("tv")); err == nil {
		t.Error("the failed insert was reported as a success")
	}
	entries, err := os.ReadDir(rig.StageDir)
	if err != nil || len(entries) != 0 {
		t.Errorf("%d staged files left, %v", len(entries), err)
	}
}

func TestRetryDoesNotReviveReplacedManualTorrent(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	first, err := rig.Commander.Add(t.Context(), torrentRequest("books"))
	if err != nil {
		t.Fatal(err)
	}
	rig.RejectTorrent(t, first.Grab.State.ID, "transient")
	replacement, err := rig.Commander.Add(t.Context(), torrentRequest("books"))
	if err != nil {
		t.Fatal(err)
	}
	if replacement.Status != api.AddAccepted || replacement.Grab.State.ID == first.Grab.State.ID {
		t.Fatalf("replacement = %+v", replacement)
	}
	retried, err := rig.Commander.Retry(t.Context(), first.Grab.State.ID)
	if err != nil || retried {
		t.Errorf("Retry(first) = %v, %v; want false, nil", retried, err)
	}
}

func TestDeleteOnlyFailureSeqSparesNewerFailure(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	added, err := rig.Commander.Add(t.Context(), nzbRequest("tv"))
	if err != nil {
		t.Fatal(err)
	}
	id := added.Grab.State.ID
	rig.Apply(t, id, grab.UsenetFailed{Reason: "first", At: rig.At(t, id)})
	if _, err = rig.Commander.Retry(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	rig.Apply(t, id, grab.UsenetFailed{Reason: "second", At: rig.At(t, id)})
	if err = rig.Commander.Delete(t.Context(), id, api.DeleteOptions{
		DeleteFiles: true, OnlyPhase: grab.PhaseFailed, OnlyFailureSeq: 1,
	}); err != nil {
		t.Fatal(err)
	}
	snap, found, err := rig.Store.GetGrab(t.Context(), id)
	if err != nil || !found || snap.State.Phase != grab.PhaseFailed || snap.State.FailureSeq != 2 {
		t.Errorf("grab after stale failure_seq delete = %+v (found=%v, err=%v)", snap.State, found, err)
	}
}

func TestSweepRejectsRelativeAndSymlinkedRoots(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	if _, err := api.NewFileStager("relative").Sweep(t.Context(), nil, now); err == nil {
		t.Error("swept a relative root")
	}
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.MkdirAll(realDir, 0o750); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := api.NewFileStager(linkDir).Sweep(t.Context(), nil, now); err == nil {
		t.Error("swept a symlinked root")
	}
}

type sweepingStore struct {
	api.GrabStore

	onCreate func()
}

func (s sweepingStore) CreateGrab(ctx context.Context, st grab.State, payloadJSON string) (store.GrabSnapshot, error) {
	if s.onCreate != nil {
		s.onCreate()
	}
	return s.GrabStore.CreateGrab(ctx, st, payloadJSON)
}

func TestCreateGrabRestoresPayloadSweptByAnotherCommander(t *testing.T) {
	t.Parallel()
	rig := apitest.NewRig(t)
	stager := api.NewFileStager(rig.StageDir)
	wrapped := sweepingStore{
		GrabStore: rig.Store,
		onCreate: func() {
			_, _ = stager.Sweep(t.Context(), nil, time.Now().UTC().Add(time.Hour))
		},
	}
	commander, err := api.NewStoreCommander(api.CommanderConfig{
		Store: wrapped, Profiles: rig.Profiles, DownloadRoot: apitest.Root, Stager: stager,
	})
	if err != nil {
		t.Fatal(err)
	}
	added, err := commander.Add(t.Context(), nzbRequest("tv"))
	if err != nil {
		t.Fatal(err)
	}
	source := api.DecodePayload(added.Grab).SourceFile
	if _, err = os.Stat(source); err != nil {
		t.Errorf("staged payload missing after concurrent sweep: %v", err)
	}
}

func TestShortSessionTTLDoesNotExpireEarly(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 29, 12, 0, 0, 900_000_000, time.UTC)
	sessions, err := api.NewSessions([]byte("secret"), time.Second, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	token, err := sessions.Seal("admin", "pass")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(500 * time.Millisecond)
	if user, pass, ok := sessions.Open(token); !ok || user != "admin" || pass != "pass" {
		t.Errorf("session expired early at +500ms: %q %q %v", user, pass, ok)
	}
	now = now.Add(500 * time.Millisecond)
	if _, _, ok := sessions.Open(token); ok {
		t.Error("session remained valid at exact TTL expiry")
	}
}
