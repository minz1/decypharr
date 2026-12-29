package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	commitAttempts = 8
	infoHashBytes  = 20
)

type GrabStore interface {
	Reader
	CreateGrab(ctx context.Context, st grab.State, payloadJSON string) (store.GrabSnapshot, error)
	CommitTransition(ctx context.Context, params store.CommitTransitionParams) (store.Committed, error)
}

type CommanderConfig struct {
	Store        GrabStore
	Profiles     profile.Registry
	DownloadRoot string
	Stager       Stager
	Wake         func(grabID string)
	Now          func() time.Time
	NewID        func() string
	Logger       *slog.Logger
}

type StoreCommander struct {
	config    CommanderConfig
	admitting sync.Mutex
}

func NewStoreCommander(config CommanderConfig) (*StoreCommander, error) {
	if config.Store == nil || config.Stager == nil {
		return nil, errors.New("store commander: a store and a stager are required")
	}
	if _, err := profile.DownloadDir(config.DownloadRoot, "category", "grab"); err != nil {
		return nil, fmt.Errorf("store commander: %w", err)
	}
	if config.Wake == nil {
		config.Wake = func(string) {}
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.NewID == nil {
		config.NewID = rand.Text
	}
	if config.Logger == nil {
		config.Logger = slog.New(slog.DiscardHandler)
	}
	return &StoreCommander{config: config}, nil
}

func (c *StoreCommander) Add(ctx context.Context, request AddRequest) (AddResult, error) {
	selected, known := c.config.Profiles.ByCategory(request.Category)
	if !known {
		detail := fmt.Sprintf("no profile has the category %q", request.Category)
		return AddResult{Status: AddRefusedCategory, Detail: detail}, nil
	}
	if problem := request.problem(); problem != "" {
		return AddResult{Status: AddRefusedContent, Detail: problem}, nil
	}
	result, wakeIDs, err := c.admit(ctx, selected, request)
	if err != nil {
		return AddResult{}, fmt.Errorf("add %q: %w", request.ReleaseName, err)
	}
	for _, id := range wakeIDs {
		c.config.Wake(id)
	}
	return result, nil
}

func (c *StoreCommander) admit(
	ctx context.Context, selected profile.Profile, request AddRequest,
) (AddResult, []string, error) {
	c.admitting.Lock()
	defer c.admitting.Unlock()
	held, err := c.holders(ctx, request, selected.Category)
	switch {
	case err != nil:
		return AddResult{}, nil, err
	case held.elsewhere:
		return AddResult{Status: AddRefusedDuplicate, Detail: "the torrent is held in another category"}, nil, nil
	case held.live != nil:
		return AddResult{Status: AddAccepted, Grab: *held.live}, nil, nil
	case held.unacknowledged:
		detail := "the torrent failed and stays listed until its Arr removes it"
		return AddResult{Status: AddRefusedUnacknowledged, Detail: detail}, nil, nil
	}
	added, err := c.create(ctx, selected, request)
	if err != nil {
		return AddResult{}, nil, err
	}
	wakeIDs := c.retireLocked(ctx, held.failed)
	wakeIDs = append(wakeIDs, added.State.ID)
	return AddResult{Status: AddAccepted, Grab: added}, wakeIDs, nil
}

func (c *StoreCommander) Delete(ctx context.Context, grabID string, options DeleteOptions) error {
	woke, err := c.deleteGrab(ctx, grabID, options)
	if err != nil {
		return err
	}
	if woke {
		c.config.Wake(grabID)
	}
	return nil
}

func (c *StoreCommander) deleteGrab(ctx context.Context, grabID string, options DeleteOptions) (bool, error) {
	held, applied, err := c.apply(ctx, grabID, func(st grab.State) grab.Event {
		sparedPhase := options.OnlyPhase != grab.PhaseInvalid && st.Phase != options.OnlyPhase
		sparedSeq := options.OnlyFailureSeq > 0 && st.FailureSeq != options.OnlyFailureSeq
		if st.Phase == grab.PhaseDeleting || sparedPhase || sparedSeq {
			return nil
		}
		return grab.DeleteRequested{At: c.config.Now(), KeepFiles: !options.DeleteFiles}
	})
	if err != nil || !applied && held.State.Phase != grab.PhaseDeleting {
		return false, err
	}
	c.Discard(ctx, held)
	return applied, nil
}

func (c *StoreCommander) Discard(ctx context.Context, held store.GrabSnapshot) {
	c.discard(ctx, DecodePayload(held).SourceFile)
}

func (c *StoreCommander) Retry(ctx context.Context, grabID string) (bool, error) {
	applied, err := c.requeue(ctx, grabID)
	if applied {
		c.config.Wake(grabID)
	}
	return applied, err
}

func (c *StoreCommander) requeue(ctx context.Context, grabID string) (bool, error) {
	c.admitting.Lock()
	defer c.admitting.Unlock()
	held, found, err := c.config.Store.GetGrab(ctx, grabID)
	if err != nil || !found || held.State.Phase != grab.PhaseFailed {
		return false, err
	}
	if held.State.Protocol == grab.ProtocolTorrent {
		duplicate, dupErr := c.hasOtherLiveTorrent(ctx, held.State.LookupKey, grabID)
		if dupErr != nil || duplicate {
			return false, dupErr
		}
	}
	_, applied, err := c.apply(ctx, grabID, func(st grab.State) grab.Event {
		if st.Phase != grab.PhaseFailed {
			return nil
		}
		return grab.RetryRequested{At: c.config.Now()}
	})
	return applied, err
}

func (c *StoreCommander) hasOtherLiveTorrent(ctx context.Context, infoHash, selfID string) (bool, error) {
	found, err := c.config.Store.FindGrabsByLookupKey(ctx, infoHash)
	if err != nil {
		return false, err
	}
	for _, snapshot := range found {
		st := snapshot.State
		if st.ID == selfID || st.Protocol != grab.ProtocolTorrent {
			continue
		}
		if st.Phase != grab.PhaseDeleting && st.Phase != grab.PhaseFailed {
			return true, nil
		}
	}
	return false, nil
}

func (c *StoreCommander) CleanOrphanPayloads(
	ctx context.Context, minAge time.Duration, now time.Time,
) ([]string, error) {
	if minAge <= 0 {
		return nil, errors.New("clean orphan payloads: a minimum age protects uploads not yet committed")
	}
	c.admitting.Lock()
	defer c.admitting.Unlock()
	snapshots, err := c.config.Store.ListGrabs(ctx, store.GrabFilter{})
	if err != nil {
		return nil, fmt.Errorf("clean orphan payloads: %w", err)
	}
	keep := make(map[string]bool, len(snapshots))
	for _, snapshot := range snapshots {
		keep[snapshot.State.ID] = snapshot.State.Phase != grab.PhaseDeleting
	}
	removed, err := c.config.Stager.Sweep(ctx, keep, now.Add(-minAge))
	if err != nil {
		return removed, fmt.Errorf("clean orphan payloads: %w", err)
	}
	return removed, nil
}

func (c *StoreCommander) Pause(context.Context, string) error { return nil }

func (c *StoreCommander) Resume(context.Context, string) error { return nil }

func (c *StoreCommander) Recheck(context.Context, string) error { return nil }

func (c *StoreCommander) apply(
	ctx context.Context, grabID string, decide func(grab.State) grab.Event,
) (store.GrabSnapshot, bool, error) {
	var failure error
	for range commitAttempts {
		held, found, err := c.config.Store.GetGrab(ctx, grabID)
		if err != nil || !found {
			return held, false, err
		}
		event := decide(held.State)
		if event == nil {
			return held, false, nil
		}
		next, intents, err := grab.Transition(held.State, event)
		if err != nil {
			return held, false, fmt.Errorf("grab %s: %w", grabID, err)
		}
		deletion, _ := event.(grab.DeleteRequested)
		_, failure = c.config.Store.CommitTransition(ctx, store.CommitTransitionParams{
			From: held.State, Next: next, Intents: intents, At: c.config.Now(), KeepFiles: deletion.KeepFiles,
		})
		if failure == nil {
			return held, true, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return store.GrabSnapshot{}, false, fmt.Errorf("commit grab %s: %w", grabID, failure)
}

type holders struct {
	live           *store.GrabSnapshot
	failed         []string
	elsewhere      bool
	unacknowledged bool
}

func (c *StoreCommander) holders(ctx context.Context, request AddRequest, category string) (holders, error) {
	var out holders
	if request.Protocol != grab.ProtocolTorrent {
		return out, nil
	}
	found, err := c.config.Store.FindGrabsByLookupKey(ctx, request.InfoHash)
	if err != nil {
		return out, err
	}
	for _, snapshot := range found {
		st := snapshot.State
		switch {
		case st.Protocol != grab.ProtocolTorrent || st.Phase == grab.PhaseDeleting:
		case !strings.EqualFold(st.Admission.Category, category):
			out.elsewhere = true
		case st.Phase == grab.PhaseFailed && st.Admission.OwningArr != "":
			out.unacknowledged = true
		case st.Phase == grab.PhaseFailed:
			out.failed = append(out.failed, st.ID)
		default:
			out.live = &snapshot
		}
	}
	return out, nil
}

type stagerPresence interface {
	Exists(path string) (bool, error)
}

func (c *StoreCommander) create(
	ctx context.Context, selected profile.Profile, request AddRequest,
) (store.GrabSnapshot, error) {
	id := c.config.NewID()
	admission, err := selected.Admit(profile.AdmissionRequest{
		DownloadRoot: c.config.DownloadRoot, GrabID: id, Manual: request.Manual,
		DownloadAction: request.DownloadAction, DownloadUncached: request.DownloadUncached,
	})
	if err != nil {
		return store.GrabSnapshot{}, err
	}
	lookupKey, extension := request.InfoHash, torrentExtension
	if request.Protocol == grab.ProtocolNZB {
		lookupKey, extension = id, nzbExtension
	}
	state, err := grab.New(grab.NewParams{
		ID: id, LookupKey: lookupKey, Protocol: request.Protocol, ReleaseName: request.ReleaseName,
		Admission: admission, At: c.config.Now(),
	})
	if err != nil {
		return store.GrabSnapshot{}, err
	}
	payload := Payload{
		Magnet: request.Magnet, Size: request.Size, ArchivePassword: request.Password, Provider: request.Provider,
	}
	if len(request.Source) > 0 {
		if payload.SourceFile, err = c.config.Stager.Stage(id+extension, request.Source); err != nil {
			return store.GrabSnapshot{}, err
		}
	}
	text, err := json.Marshal(payload)
	if err != nil {
		return store.GrabSnapshot{}, err
	}
	created, err := c.config.Store.CreateGrab(ctx, state, string(text))
	if err != nil {
		c.discard(ctx, payload.SourceFile)
		return store.GrabSnapshot{}, err
	}
	if err = c.ensureStaged(id+extension, payload.SourceFile, request.Source); err != nil {
		return store.GrabSnapshot{}, err
	}
	return created, nil
}

func (c *StoreCommander) ensureStaged(name, staged string, content []byte) error {
	if staged == "" {
		return nil
	}
	checker, ok := c.config.Stager.(stagerPresence)
	if !ok {
		return nil
	}
	present, err := checker.Exists(staged)
	if err != nil {
		return err
	}
	if present {
		return nil
	}
	_, err = c.config.Stager.Stage(name, content)
	return err
}

func (c *StoreCommander) retireLocked(ctx context.Context, grabIDs []string) []string {
	var woke []string
	for _, id := range grabIDs {
		applied, err := c.deleteGrab(ctx, id, DeleteOptions{DeleteFiles: true, OnlyPhase: grab.PhaseFailed})
		if err != nil {
			c.config.Logger.WarnContext(ctx, "the replaced failed grab was not deleted", "grab", id, "error", err)
			continue
		}
		if applied {
			woke = append(woke, id)
		}
	}
	return woke
}

func (c *StoreCommander) discard(ctx context.Context, staged string) {
	if staged == "" {
		return
	}
	if err := c.config.Stager.Discard(staged); err != nil {
		c.config.Logger.WarnContext(ctx, "the staged upload was not removed", "error", err)
	}
}

func (r AddRequest) problem() string {
	switch {
	case !r.Protocol.Valid():
		return "the protocol is neither torrent nor nzb"
	case strings.TrimSpace(r.ReleaseName) == "":
		return "the release has no name"
	case r.DownloadAction != "" && !r.DownloadAction.Valid():
		return "the download action is unknown"
	case r.Protocol == grab.ProtocolTorrent && !validInfoHash(r.InfoHash):
		return "the torrent has no usable v1 infohash"
	case r.Protocol == grab.ProtocolNZB && len(r.Source) == 0:
		return "the nzb is empty"
	}
	return ""
}

func validInfoHash(text string) bool {
	raw, err := hex.DecodeString(text)
	return err == nil && len(raw) == infoHashBytes && strings.Trim(text, "0") != ""
}
