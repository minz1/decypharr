package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/state"
)

type PlacementFilesUpdate struct {
	Placement grab.PlacementRef
	FilesJSON string
}

type CommitTransitionParams struct {
	From           grab.State
	Next           grab.State
	Intents        []grab.Intent
	PlacementFiles *PlacementFilesUpdate
	At             time.Time
	KeepFiles      bool
}

type AttachPlacementParams struct {
	From              grab.State
	Provider          string
	AccountID         string
	ProviderTorrentID string
	ProviderPhase     grab.ProviderPhase
	AddedAt           time.Time
	At                time.Time
	FilesJSON         string
}

type Committed struct {
	Grab      GrabSnapshot
	Placement grab.PlacementRef
	Intents   []OutboxIntent
}

func (s *Store) CommitTransition(ctx context.Context, params CommitTransitionParams) (Committed, error) {
	from, next := params.From, params.Next
	return writing(ctx, s, "commit grab "+from.ID, func(tx *sql.Tx) (Committed, error) {
		current, err := expectGrab(ctx, tx, from)
		if err != nil {
			return Committed{}, err
		}
		if next.Active.Named() && next.Active != current.State.Active {
			return Committed{}, errors.New("a new placement is attached with AttachPlacement")
		}
		files, err := params.files()
		if err != nil {
			return Committed{}, err
		}
		if files != "" && next == current.State {
			next.UpdatedAt = from.UpdatedAt.Add(time.Nanosecond)
			if at := instant(nanos(params.At)); at.After(next.UpdatedAt) {
				next.UpdatedAt = at
			}
		}
		return apply(ctx, tx, change{
			current: current.State, next: next, intents: params.Intents, files: files, at: next.UpdatedAt,
			placements: refs(current), keepFiles: params.KeepFiles,
		})
	})
}

func (p CommitTransitionParams) files() (string, error) {
	if p.PlacementFiles == nil {
		return "", nil
	}
	placement, held := p.PlacementFiles.Placement, p.Next.Active
	switch {
	case !placement.Named():
		return "", errors.New("the files name no placement")
	case placement != held:
		return "", &ConflictError{entityGrab, p.From.ID, fmt.Sprintf(
			"the files belong to attempt %d, but it holds attempt %d", placement.AttemptID(), held.AttemptID())}
	case p.PlacementFiles.FilesJSON == "":
		return "", errors.New("the files are empty")
	}
	if err := datedIfSet(p.At, "time"); err != nil {
		return "", err
	}
	return jsonText(p.PlacementFiles.FilesJSON, "")
}

func (s *Store) AttachPlacement(ctx context.Context, params AttachPlacementParams) (Committed, error) {
	type result struct {
		committed Committed
		orphaned  bool
	}
	what := "attach a placement to grab " + params.From.ID
	out, err := writing(ctx, s, what, func(tx *sql.Tx) (result, error) {
		current, found, err := findGrab(ctx, tx, params.From.ID)
		if err != nil {
			return result{}, err
		}
		if !found {
			return result{orphaned: true}, orphan(ctx, tx, params)
		}
		done, err := attach(ctx, tx, current, params)
		return result{committed: done}, err
	})
	if err == nil && out.orphaned {
		err = fmt.Errorf("%s: %w", what, &NotFoundError{entityGrab, params.From.ID})
	}
	return out.committed, err
}

func expectGrab(ctx context.Context, tx *sql.Tx, from grab.State) (GrabSnapshot, error) {
	current, err := mustFindGrab(ctx, tx, from.ID)
	if err != nil {
		return GrabSnapshot{}, err
	}
	return current, unchanged(current.State, from)
}

func unchanged(at, from grab.State) error {
	if at.Phase != from.Phase || !at.UpdatedAt.Equal(from.UpdatedAt) {
		return &ConflictError{entityGrab, from.ID, fmt.Sprintf(
			"it is %s since update %d, not %s since update %d",
			at.Phase, nanos(at.UpdatedAt), from.Phase, nanos(from.UpdatedAt))}
	}
	return nil
}

func (p AttachPlacementParams) key() grab.PlacementKey {
	return grab.PlacementKey{
		Provider: p.Provider, AccountID: p.AccountID, ProviderTorrentID: p.ProviderTorrentID,
	}
}

func orphan(ctx context.Context, tx *sql.Tx, params AttachPlacementParams) error {
	_, err := insertIntent(ctx, tx, OutboxIntent{
		Intent: grab.DeleteOrphanPlacement(params.From.ID, params.key(),
			"the grab was deleted before the provider returned"),
		CreatedAt: params.At,
	})
	return err
}

func attach(ctx context.Context, tx *sql.Tx, held GrabSnapshot, params AttachPlacementParams) (Committed, error) {
	current := held.State
	if err := unchanged(current, params.From); err != nil {
		return Committed{}, err
	}
	if err := errors.Join(
		notBeingDeleted(ctx, tx, entityGrab, current.ID, params.key()),
		notBeingReconciled(ctx, tx, entityGrab, current.ID, params.key(), current.LookupKey),
	); err != nil {
		return Committed{}, err
	}
	ref, err := insertPlacement(ctx, tx, params)
	if err != nil {
		return Committed{}, err
	}
	next, intents, err := grab.Transition(current, grab.PlacementAttached{
		Placement: ref, AddedAt: params.AddedAt, ProviderPhase: params.ProviderPhase, At: params.At,
	})
	if err != nil {
		return Committed{}, err
	}
	out, err := apply(ctx, tx, change{
		current: current, next: next, intents: intents, at: params.At, placements: append(refs(held), ref),
	})
	out.Placement = ref
	return out, err
}

type change struct {
	placements []grab.PlacementRef
	current    grab.State
	next       grab.State
	intents    []grab.Intent
	files      string
	at         time.Time
	keepFiles  bool
}

func refs(held GrabSnapshot) []grab.PlacementRef {
	out := make([]grab.PlacementRef, 0, len(held.Placements)+1)
	for _, placement := range held.Placements {
		out = append(out, placement.Ref)
	}
	return out
}

func apply(ctx context.Context, tx *sql.Tx, c change) (Committed, error) {
	if err := c.check(); err != nil {
		return Committed{}, err
	}
	if err := syncPlacements(ctx, tx, c); err != nil {
		return Committed{}, err
	}
	if err := updateGrab(ctx, tx, c.next); err != nil {
		return Committed{}, err
	}
	if err := cancelSuperseded(ctx, tx, c); err != nil {
		return Committed{}, err
	}
	stored := make([]OutboxIntent, 0, len(c.intents))
	for _, intent := range c.intents {
		kept, err := insertIntent(ctx, tx, OutboxIntent{Intent: intent, NextAttemptAt: c.at, CreatedAt: c.at})
		if err != nil {
			return Committed{}, err
		}
		stored = append(stored, kept)
	}
	after, err := mustFindGrab(ctx, tx, c.next.ID)
	if err != nil {
		return Committed{}, err
	}
	if after.State != c.next {
		return Committed{}, fmt.Errorf("the state does not survive storage: %+v became %+v", c.next, after.State)
	}
	return Committed{Grab: after, Intents: stored}, nil
}

func (c change) check() error {
	from, to := c.current, c.next
	switch {
	case to.ID != from.ID || to.LookupKey != from.LookupKey || to.Protocol != from.Protocol ||
		to.ReleaseName != from.ReleaseName || to.Admission != from.Admission || to.CreatedAt != from.CreatedAt:
		return errors.New("a fact frozen on admission changed")
	case to.Phase != from.Phase && !state.Legal(grab.Successors, from.Phase, to.Phase):
		return fmt.Errorf("a grab may not move from %s to %s", from.Phase, to.Phase)
	case to != from && !to.UpdatedAt.After(from.UpdatedAt):
		return errors.New("the change does not move the update time")
	case to.FailureSeq < from.FailureSeq:
		return errors.New("the failure count went back")
	}
	for _, intent := range c.intents {
		if err := c.checkIntent(intent); err != nil {
			return err
		}
	}
	return c.checkOwed()
}

func (c change) checkIntent(intent grab.Intent) error {
	if err := intent.Validate(); err != nil {
		return err
	}
	to := c.next
	if intent.GrabID != to.ID {
		return fmt.Errorf("a %s intent belongs to grab %q", intent.Kind, intent.GrabID)
	}
	switch intent.Kind {
	case grab.IntentArrFail:
		if to.Phase != grab.PhaseFailed || to.FailureSeq != intent.FailureSeq || to.FailureVerdict != intent.Verdict ||
			to.Admission.OwningArr != intent.Arr || to.LookupKey != intent.DownloadID {
			return fmt.Errorf("arr_fail %d of %q to %q does not match the state it is stored with",
				intent.FailureSeq, intent.DownloadID, intent.Arr)
		}
	case grab.IntentDirCleanup:
		if c.keepFiles {
			return errors.New("a keep-files transition must not queue dir_cleanup")
		}
		if to.Admission.DownloadDir != intent.DownloadDir {
			return fmt.Errorf("the directory %q is not the one the grab was admitted with", intent.DownloadDir)
		}
	case grab.IntentProviderDelete:
		if !slices.Contains(c.placements, intent.Placement) {
			return fmt.Errorf("the grab never had the placement %+v", intent.Target())
		}
	case grab.IntentArrReacquire:
		return errors.New("a grab owes no arr_reacquire")
	}
	return nil
}

func (c change) checkOwed() error {
	from, to := c.current, c.next
	var owed []grab.Intent
	if to.FailureSeq > from.FailureSeq && to.Admission.OwningArr != "" {
		owed = append(owed, grab.Intent{Kind: grab.IntentArrFail, GrabID: to.ID, FailureSeq: to.FailureSeq})
	}
	deleted := to.Phase == grab.PhaseDeleting && from.Phase != grab.PhaseDeleting
	if deleted && !c.keepFiles {
		owed = append(owed, grab.Intent{Kind: grab.IntentDirCleanup, GrabID: to.ID})
	}
	condemned := to.FailureSeq > from.FailureSeq && to.FailureVerdict.Kind() == outcome.VerdictProviderRejected
	if from.Active.Named() && (deleted || condemned) {
		owed = append(owed, grab.Intent{Kind: grab.IntentProviderDelete, GrabID: to.ID, Placement: from.Active})
	}
	for _, debt := range owed {
		key := debt.DedupeKey()
		if !slices.ContainsFunc(c.intents, func(i grab.Intent) bool { return i.DedupeKey() == key }) {
			return fmt.Errorf("the move to %s owes the intent %s", to.Phase, key)
		}
	}
	return nil
}

func insertPlacement(ctx context.Context, tx *sql.Tx, params AttachPlacementParams) (grab.PlacementRef, error) {
	if err := dated(params.AddedAt, "add time"); err != nil {
		return grab.PlacementRef{}, err
	}
	files, err := jsonText(params.FilesJSON, emptyList)
	if err != nil {
		return grab.PlacementRef{}, err
	}
	inserted, err := tx.ExecContext(ctx, `INSERT INTO placements
			(grab_id, provider, account_id, provider_torrent_id, status, added_at_ns, files_json)
		VALUES (:grab, :provider, :account, :torrent, 'dropped', :added_at, :files)`,
		sql.Named("grab", params.From.ID), sql.Named("provider", params.Provider),
		sql.Named("account", params.AccountID), sql.Named("torrent", params.ProviderTorrentID),
		sql.Named("added_at", nanos(params.AddedAt)), sql.Named("files", files))
	if err != nil {
		return grab.PlacementRef{}, err
	}
	attempt, err := inserted.LastInsertId()
	if err != nil {
		return grab.PlacementRef{}, err
	}
	return grab.NewPlacementRef(params.Provider, params.AccountID, params.ProviderTorrentID, grab.AttemptID(attempt))
}

func syncPlacements(ctx context.Context, tx *sql.Tx, c change) error {
	if held := c.current.Active; held.Named() && held != c.next.Active {
		released := PlacementDropped
		if c.next.Phase == grab.PhaseFailed {
			released = PlacementFailed
		}
		if _, err := tx.ExecContext(ctx, "UPDATE placements SET status = :status WHERE attempt_id = :attempt",
			sql.Named("status", string(released)), sql.Named("attempt", int64(held.AttemptID()))); err != nil {
			return err
		}
	}
	if !c.next.Active.Named() {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE placements SET status = :status, progress = :progress,
			downloaded_at_ns = :downloaded_at, links_ready_at_ns = :links_ready_at,
			files_json = coalesce(nullif(:files, ''), files_json)
		WHERE attempt_id = :attempt`,
		sql.Named("status", string(liveStatus(c.next))), sql.Named("progress", c.next.Progress),
		sql.Named("downloaded_at", nanos(c.next.DownloadedAt)), sql.Named("links_ready_at", nanos(c.next.LinksReadyAt)),
		sql.Named("files", c.files), sql.Named("attempt", int64(c.next.Active.AttemptID())))
	return err
}

func liveStatus(st grab.State) PlacementStatus {
	switch st.ProviderPhase {
	case grab.ProviderDownloading:
		return PlacementDownloading
	case grab.ProviderFinalizing, grab.ProviderReady:
		return PlacementDownloaded
	case grab.ProviderUnknown, grab.ProviderQueued:
	}
	return PlacementQueued
}

func cancelSuperseded(ctx context.Context, tx *sql.Tx, c change) error {
	which := failures{grabID: c.next.ID}
	if c.next.Phase == grab.PhaseFailed {
		which.except = grab.Intent{
			Kind: grab.IntentArrFail, GrabID: c.next.ID, FailureSeq: c.next.FailureSeq,
		}.DedupeKey()
	}
	return cancelFailures(ctx, tx, c.at, which)
}
