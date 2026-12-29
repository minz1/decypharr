package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/outcome/persisted"
)

type PlacementStatus string

const (
	PlacementQueued      PlacementStatus = "queued"
	PlacementDownloading PlacementStatus = "downloading"
	PlacementDownloaded  PlacementStatus = "downloaded"
	PlacementFailed      PlacementStatus = "failed"
	PlacementDropped     PlacementStatus = "dropped"
)

func (s PlacementStatus) Live() bool { return s != PlacementFailed && s != PlacementDropped }

type PlacementSnapshot struct {
	Ref          grab.PlacementRef
	GrabID       string
	Status       PlacementStatus
	Progress     float64
	AddedAt      time.Time
	DownloadedAt time.Time
	LinksReadyAt time.Time
	FilesJSON    string
}

func (p PlacementSnapshot) Context() outcome.PlacementContext {
	return outcome.PlacementContext{
		Provider: p.Ref.Provider(), AccountID: p.Ref.AccountID(), ProviderTorrentID: p.Ref.ProviderTorrentID(),
		AddedAt: p.AddedAt,
	}
}

type GrabSnapshot struct {
	State       grab.State
	PayloadJSON string
	Placements  []PlacementSnapshot
}

func (g GrabSnapshot) ActivePlacement() (PlacementSnapshot, bool) {
	for _, placement := range g.Placements {
		if g.State.Active.Named() && placement.Ref == g.State.Active {
			return placement, true
		}
	}
	return PlacementSnapshot{}, false
}

type GrabFilter struct {
	Phases      []grab.Phase
	ProfileName string
	Category    string
	Protocol    grab.Protocol
}

const (
	selectGrabs = `SELECT id, lookup_key, protocol, profile_name, category, release_name, download_action,
		download_uncached, owning_arr, manual, download_dir, phase, phase_since_ns, provider_phase,
		stalled_since_ns, throttle_count, failure_seq, failure_reason, failure_verdict, failure_at_ns,
		active_attempt_id, nzb_meta_id, payload_json, created_at_ns, updated_at_ns FROM grabs `
	oldestGrabFirst  = ` ORDER BY created_at_ns, id`
	selectPlacements = `SELECT attempt_id, grab_id, provider, account_id, provider_torrent_id, status, progress,
		added_at_ns, downloaded_at_ns, links_ready_at_ns, files_json FROM placements
		WHERE grab_id = :grab ORDER BY attempt_id`
)

func (s *Store) CreateGrab(ctx context.Context, st grab.State, payloadJSON string) (GrabSnapshot, error) {
	return writing(ctx, s, "create grab "+st.ID, func(tx *sql.Tx) (GrabSnapshot, error) {
		payload, err := jsonText(payloadJSON, emptyObject)
		if err != nil {
			return GrabSnapshot{}, err
		}
		admitted, err := grab.New(grab.NewParams{
			ID: st.ID, LookupKey: st.LookupKey, Protocol: st.Protocol, ReleaseName: st.ReleaseName,
			Admission: st.Admission, At: st.CreatedAt,
		})
		if err != nil {
			return GrabSnapshot{}, err
		}
		if admitted != st {
			return GrabSnapshot{}, errors.New("the grab is not freshly admitted")
		}
		if _, taken, findErr := findGrab(ctx, tx, st.ID); findErr != nil || taken {
			return GrabSnapshot{}, firstError(findErr, &ConflictError{entityGrab, st.ID, "the id is taken"})
		}
		if err = noRunningFailure(ctx, tx, st); err != nil {
			return GrabSnapshot{}, err
		}
		if err = insertGrab(ctx, tx, st, payload); err != nil {
			return GrabSnapshot{}, err
		}
		if err = replaceFailures(ctx, tx, st); err != nil {
			return GrabSnapshot{}, err
		}
		return mustFindGrab(ctx, tx, st.ID)
	})
}

func noRunningFailure(ctx context.Context, tx *sql.Tx, st grab.State) error {
	if st.Admission.OwningArr == "" {
		return nil
	}
	return failNotRunning(ctx, tx, st.ID, st.Admission.OwningArr, st.LookupKey)
}

func replaceFailures(ctx context.Context, tx *sql.Tx, st grab.State) error {
	if st.Admission.OwningArr == "" {
		return nil
	}
	return cancelFailures(ctx, tx, st.CreatedAt, failures{arr: st.Admission.OwningArr, downloadID: st.LookupKey})
}

func firstError(err, otherwise error) error {
	if err != nil {
		return err
	}
	return otherwise
}

func (s *Store) GetGrab(ctx context.Context, grabID string) (GrabSnapshot, bool, error) {
	found, err := reading(ctx, s, "read grab "+grabID, func(tx *sql.Tx) ([]GrabSnapshot, error) {
		return loadGrabs(ctx, tx, selectGrabs+"WHERE id = :id", sql.Named("id", grabID))
	})
	return first(found, err)
}

func (s *Store) ListGrabs(ctx context.Context, filter GrabFilter) ([]GrabSnapshot, error) {
	return reading(ctx, s, "list grabs", func(tx *sql.Tx) ([]GrabSnapshot, error) {
		names := make([]string, 0, len(filter.Phases))
		for _, phase := range filter.Phases {
			names = append(names, phase.String())
		}
		phases, err := jsonList(names)
		if err != nil {
			return nil, err
		}
		return loadGrabs(ctx, tx, selectGrabs+`WHERE (:phases = '[]' OR phase IN (SELECT value FROM json_each(:phases)))
			AND (:profile = '' OR profile_name = :profile) AND (:category = '' OR category = :category)
			AND (:protocol = '' OR protocol = :protocol)`+oldestGrabFirst,
			sql.Named("phases", phases), sql.Named("profile", filter.ProfileName),
			sql.Named("category", filter.Category), sql.Named("protocol", string(filter.Protocol)))
	})
}

func (s *Store) FindGrabsByLookupKey(ctx context.Context, lookupKey string) ([]GrabSnapshot, error) {
	return reading(ctx, s, "find grabs of "+lookupKey, func(tx *sql.Tx) ([]GrabSnapshot, error) {
		return loadGrabs(ctx, tx, selectGrabs+`WHERE lookup_key = :key
			OR (lookup_key = lower(:key) AND protocol = 'torrent')`+oldestGrabFirst, sql.Named("key", lookupKey))
	})
}

func (s *Store) DeleteGrab(ctx context.Context, grabID string) (bool, error) {
	return writing(ctx, s, "delete grab "+grabID, func(tx *sql.Tx) (bool, error) {
		current, found, err := findGrab(ctx, tx, grabID)
		if err != nil || !found {
			return false, err
		}
		if phase := current.State.Phase; phase != grab.PhaseDeleting {
			return false, &ConflictError{entityGrab, grabID, "it is " + phase.String() + ", not deleting"}
		}
		if err = cancelFailures(ctx, tx, current.State.UpdatedAt, failures{grabID: grabID}); err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM grabs WHERE id = :id", sql.Named("id", grabID))
		return err == nil, err
	})
}

func (s *Store) PlacementReferenceCount(
	ctx context.Context, provider, accountID, providerTorrentID string,
) (int, error) {
	return reading(ctx, s, "count placement references", func(tx *sql.Tx) (int, error) {
		return count(ctx, tx, `SELECT
			(SELECT count(*) FROM placements WHERE provider = :provider AND account_id = :account
				AND provider_torrent_id = :torrent AND status NOT IN ('failed', 'dropped')) +
			(SELECT count(*) FROM library_placements WHERE provider = :provider AND account_id = :account
				AND provider_torrent_id = :torrent)`,
			sql.Named("provider", provider), sql.Named("account", accountID), sql.Named("torrent", providerTorrentID))
	})
}

func findGrab(ctx context.Context, tx *sql.Tx, grabID string) (GrabSnapshot, bool, error) {
	return first(loadGrabs(ctx, tx, selectGrabs+"WHERE id = :id", sql.Named("id", grabID)))
}

func mustFindGrab(ctx context.Context, tx *sql.Tx, grabID string) (GrabSnapshot, error) {
	found, ok, err := findGrab(ctx, tx, grabID)
	if err == nil && !ok {
		err = &NotFoundError{entityGrab, grabID}
	}
	return found, err
}

type grabRow struct {
	snapshot GrabSnapshot
	active   sql.NullInt64
}

func loadGrabs(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]GrabSnapshot, error) {
	rows, err := collect(ctx, tx, scanGrab, query, args...)
	if err != nil {
		return nil, err
	}
	out := make([]GrabSnapshot, 0, len(rows))
	for _, row := range rows {
		held := row.snapshot
		held.Placements, err = collect(ctx, tx, scanPlacement, selectPlacements, sql.Named("grab", held.State.ID))
		if err != nil {
			return nil, err
		}
		if row.active.Valid {
			if err = activate(&held.State, held.Placements, grab.AttemptID(row.active.Int64)); err != nil {
				return nil, err
			}
		}
		out = append(out, held)
	}
	return out, nil
}

func activate(st *grab.State, placements []PlacementSnapshot, attempt grab.AttemptID) error {
	for _, placement := range placements {
		if placement.Ref.AttemptID() == attempt {
			st.Active, st.Progress = placement.Ref, placement.Progress
			st.DownloadedAt, st.LinksReadyAt = placement.DownloadedAt, placement.LinksReadyAt
			return nil
		}
	}
	return fmt.Errorf("grab %s holds attempt %d, which is not one of its placements", st.ID, attempt)
}

func scanGrab(row scanner) (grabRow, error) {
	var (
		out                                                         grabRow
		phase, verdict                                              string
		phaseSince, stalledSince, failureAt, createdAt, updatedAtNs int64
	)
	st := &out.snapshot.State
	if err := row.Scan(&st.ID, &st.LookupKey, &st.Protocol, &st.Admission.ProfileName, &st.Admission.Category,
		&st.ReleaseName, &st.Admission.DownloadAction, &st.Admission.DownloadUncached, &st.Admission.OwningArr,
		&st.Admission.Manual, &st.Admission.DownloadDir, &phase, &phaseSince, &st.ProviderPhase, &stalledSince,
		&st.ThrottleCount, &st.FailureSeq, &st.FailureReason, &verdict, &failureAt, &out.active, &st.NZBMetaID,
		&out.snapshot.PayloadJSON, &createdAt, &updatedAtNs); err != nil {
		return grabRow{}, err
	}
	var err error
	if st.Phase, err = grab.ParsePhase(phase); err != nil {
		return grabRow{}, err
	}
	if st.FailureVerdict, err = persisted.DecodeVerdict(verdict); err != nil {
		return grabRow{}, err
	}
	st.PhaseSince, st.StalledSince, st.FailureAt = instant(phaseSince), instant(stalledSince), instant(failureAt)
	st.CreatedAt, st.UpdatedAt = instant(createdAt), instant(updatedAtNs)
	return out, nil
}

func scanPlacement(row scanner) (PlacementSnapshot, error) {
	var (
		out                                PlacementSnapshot
		attempt                            grab.AttemptID
		provider, account, torrent         string
		addedAt, downloadedAt, linksReadyA int64
	)
	if err := row.Scan(&attempt, &out.GrabID, &provider, &account, &torrent, &out.Status, &out.Progress,
		&addedAt, &downloadedAt, &linksReadyA, &out.FilesJSON); err != nil {
		return PlacementSnapshot{}, err
	}
	ref, err := grab.NewPlacementRef(provider, account, torrent, attempt)
	if err != nil {
		return PlacementSnapshot{}, err
	}
	out.Ref, out.AddedAt = ref, instant(addedAt)
	out.DownloadedAt, out.LinksReadyAt = instant(downloadedAt), instant(linksReadyA)
	return out, nil
}

func datedState(st grab.State) error {
	return errors.Join(
		dated(st.CreatedAt, "creation time"), dated(st.UpdatedAt, "update time"), dated(st.PhaseSince, "phase time"),
		datedIfSet(st.StalledSince, "stall time"), datedIfSet(st.FailureAt, "failure time"),
		datedIfSet(st.DownloadedAt, "download time"), datedIfSet(st.LinksReadyAt, "link time"),
	)
}

func grabValues(st grab.State) ([]any, error) {
	verdict, err := st.FailureVerdict.MarshalText()
	if err = errors.Join(err, datedState(st)); err != nil {
		return nil, err
	}
	return []any{
		sql.Named("id", st.ID), sql.Named("phase", st.Phase.String()), sql.Named("phase_since", nanos(st.PhaseSince)),
		sql.Named("provider_phase", string(st.ProviderPhase)), sql.Named("stalled_since", nanos(st.StalledSince)),
		sql.Named("throttle_count", st.ThrottleCount), sql.Named("failure_seq", st.FailureSeq),
		sql.Named("failure_reason", st.FailureReason), sql.Named("failure_verdict", string(verdict)),
		sql.Named("failure_at", nanos(st.FailureAt)), sql.Named("active", int64(st.Active.AttemptID())),
		sql.Named("nzb_meta_id", st.NZBMetaID), sql.Named("updated_at", nanos(st.UpdatedAt)),
	}, nil
}

func insertGrab(ctx context.Context, tx *sql.Tx, st grab.State, payload string) error {
	values, err := grabValues(st)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO grabs (id, lookup_key, protocol, profile_name, category, release_name,
			download_action, download_uncached, owning_arr, manual, download_dir, phase, phase_since_ns, provider_phase,
			stalled_since_ns, throttle_count, failure_seq, failure_reason, failure_verdict, failure_at_ns,
			active_attempt_id, nzb_meta_id, payload_json, created_at_ns, updated_at_ns)
		VALUES (:id, :lookup_key, :protocol, :profile_name, :category, :release_name,
			:download_action, :download_uncached, :owning_arr, :manual, :download_dir, :phase, :phase_since,
			:provider_phase, :stalled_since, :throttle_count, :failure_seq, :failure_reason, :failure_verdict,
			:failure_at, nullif(:active, 0), :nzb_meta_id, :payload, :created_at, :updated_at)`,
		append(
			values,
			sql.Named("lookup_key", st.LookupKey),
			sql.Named("protocol", string(st.Protocol)),
			sql.Named("profile_name", st.Admission.ProfileName),
			sql.Named("category", st.Admission.Category),
			sql.Named(
				"release_name",
				st.ReleaseName,
			),
			sql.Named("download_action", string(st.Admission.DownloadAction)),
			sql.Named("download_uncached", st.Admission.DownloadUncached),
			sql.Named("owning_arr", st.Admission.OwningArr),
			sql.Named("manual", st.Admission.Manual),
			sql.Named("download_dir", st.Admission.DownloadDir),
			sql.Named("payload", payload),
			sql.Named("created_at", nanos(st.CreatedAt)),
		)...)
	return err
}

func updateGrab(ctx context.Context, tx *sql.Tx, st grab.State) error {
	values, err := grabValues(st)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE grabs SET phase = :phase, phase_since_ns = :phase_since,
			provider_phase = :provider_phase, stalled_since_ns = :stalled_since, throttle_count = :throttle_count,
			failure_seq = :failure_seq, failure_reason = :failure_reason, failure_verdict = :failure_verdict,
			failure_at_ns = :failure_at, active_attempt_id = nullif(:active, 0), nzb_meta_id = :nzb_meta_id,
			updated_at_ns = :updated_at
		WHERE id = :id`, values...)
	return err
}
