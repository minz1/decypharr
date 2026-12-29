package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

type LibraryFile struct {
	ID        string
	Name      string
	RelPath   string
	SizeBytes int64
	Deleted   bool
}

type LibraryPlacement struct {
	Key          grab.PlacementKey
	FilesJSON    string
	DownloadedAt time.Time
}

type PublishLibraryItemParams struct {
	ID                string
	Protocol          grab.Protocol
	Name              string
	Category          string
	MountPath         string
	Active            grab.PlacementKey
	NZBMetaID         string
	Files             []LibraryFile
	Placements        []LibraryPlacement
	PublishedAt       time.Time
	ExpectedUpdatedAt time.Time
}

type LibraryFileSnapshot struct {
	LibraryFile

	ItemID string
}

type LibraryPlacementSnapshot struct {
	LibraryPlacement

	ItemID string
}

type LibraryItemSnapshot struct {
	ID         string
	Protocol   grab.Protocol
	Name       string
	Category   string
	MountPath  string
	Active     grab.PlacementKey
	NZBMetaID  string
	Bad        bool
	Files      []LibraryFileSnapshot
	Placements []LibraryPlacementSnapshot
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

const (
	selectItems = `SELECT id, protocol, name, category, mount_path, active_provider, active_account_id,
		active_torrent_id, nzb_meta_id, bad, created_at_ns, updated_at_ns FROM library_items `
	selectFiles = `SELECT file_id, item_id, name, rel_path, size_bytes, deleted FROM library_files `
)

func (s *Store) PublishLibraryItem(
	ctx context.Context, params PublishLibraryItemParams,
) (LibraryItemSnapshot, error) {
	return writing(ctx, s, "publish library item "+params.ID, func(tx *sql.Tx) (LibraryItemSnapshot, error) {
		current, found, err := findItem(ctx, tx, params.ID)
		if err != nil {
			return LibraryItemSnapshot{}, err
		}
		return publishItem(ctx, tx, current, found, params)
	})
}

func publishItem(
	ctx context.Context, tx *sql.Tx, current LibraryItemSnapshot, found bool, params PublishLibraryItemParams,
) (LibraryItemSnapshot, error) {
	if err := params.check(); err != nil {
		return LibraryItemSnapshot{}, err
	}
	if !found && !params.ExpectedUpdatedAt.IsZero() {
		return LibraryItemSnapshot{}, &ConflictError{entityItem, params.ID, "it was deleted"}
	}
	if found {
		var err error
		if params.PublishedAt, err = params.follow(current); err != nil {
			return LibraryItemSnapshot{}, err
		}
	}
	if err := upsertItem(ctx, tx, params); err != nil {
		return LibraryItemSnapshot{}, err
	}
	if err := replaceFiles(ctx, tx, params); err != nil {
		return LibraryItemSnapshot{}, err
	}
	if err := replacePlacements(ctx, tx, current, params); err != nil {
		return LibraryItemSnapshot{}, err
	}
	if err := recoverReacquires(ctx, tx, params.ID, nil, params.PublishedAt); err != nil {
		return LibraryItemSnapshot{}, err
	}
	return mustFindItem(ctx, tx, params.ID)
}

func (p PublishLibraryItemParams) follow(current LibraryItemSnapshot) (time.Time, error) {
	if current.Protocol != p.Protocol {
		return time.Time{}, &ConflictError{entityItem, p.ID, "it is published as " + string(current.Protocol)}
	}
	if !p.ExpectedUpdatedAt.IsZero() {
		if err := current.expect(p.ExpectedUpdatedAt); err != nil {
			return time.Time{}, err
		}
	}
	return current.nextUpdate(p.PublishedAt)
}

func (i LibraryItemSnapshot) expect(updatedAt time.Time) error {
	if i.UpdatedAt.Equal(updatedAt) {
		return nil
	}
	return &ConflictError{entityItem, i.ID, fmt.Sprintf("it was updated at %v, not %v", i.UpdatedAt, updatedAt)}
}

func (i LibraryItemSnapshot) nextUpdate(at time.Time) (time.Time, error) {
	if at.Before(i.UpdatedAt) {
		return time.Time{}, &ConflictError{
			entityItem,
			i.ID,
			fmt.Sprintf("it was updated at %v, after %v", i.UpdatedAt, at),
		}
	}
	if at.Equal(i.UpdatedAt) {
		at = at.Add(time.Nanosecond)
	}
	return at, dated(at, "update time")
}

func replacePlacements(
	ctx context.Context, tx *sql.Tx, current LibraryItemSnapshot, params PublishLibraryItemParams,
) error {
	for _, placement := range params.Placements {
		if err := notBeingDeleted(ctx, tx, entityItem, params.ID, placement.Key); err != nil {
			return err
		}
		if err := displace(ctx, tx, current, placement.Key, params.PublishedAt); err != nil {
			return err
		}
		if err := upsertLibraryPlacement(ctx, tx, params.ID, placement); err != nil {
			return err
		}
	}
	return nil
}

func displace(
	ctx context.Context, tx *sql.Tx, current LibraryItemSnapshot, key grab.PlacementKey, at time.Time,
) error {
	for _, held := range current.Placements {
		if held.Key == key || held.Key.Provider != key.Provider || held.Key.AccountID != key.AccountID {
			continue
		}
		if _, err := insertIntent(ctx, tx, OutboxIntent{
			Intent: grab.DeleteLibraryPlacement(current.ID, fmt.Sprintf("republish:%d", nanos(at)), held.Key,
				"displaced by a newer library placement"),
			CreatedAt: at,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (p PublishLibraryItemParams) check() error {
	if err := dated(p.PublishedAt, "publish time"); err != nil {
		return err
	}
	if p.Protocol == grab.ProtocolNZB {
		if p.Active != (grab.PlacementKey{}) || len(p.Placements) > 0 {
			return errors.New("an NZB item has no provider placement")
		}
		return nil
	}
	if !slices.ContainsFunc(p.Placements, func(l LibraryPlacement) bool { return l.Key == p.Active }) {
		return errors.New("the active placement is not one of the published placements")
	}
	accounts := map[grab.PlacementKey]bool{}
	for _, placement := range p.Placements {
		account := placement.Key
		account.ProviderTorrentID = ""
		if accounts[account] {
			return fmt.Errorf("two placements at %q", account.Bucket())
		}
		accounts[account] = true
	}
	return nil
}

func (s *Store) GetLibraryItem(ctx context.Context, itemID string) (LibraryItemSnapshot, bool, error) {
	found, err := reading(ctx, s, "read library item "+itemID, func(tx *sql.Tx) ([]LibraryItemSnapshot, error) {
		return loadItems(ctx, tx, selectItems+"WHERE id = :id", sql.Named("id", itemID))
	})
	return first(found, err)
}

func (s *Store) ListLibraryItems(ctx context.Context) ([]LibraryItemSnapshot, error) {
	return reading(ctx, s, "list library items", func(tx *sql.Tx) ([]LibraryItemSnapshot, error) {
		return loadItems(ctx, tx, selectItems+"ORDER BY created_at_ns, id")
	})
}

func (s *Store) GetLibraryFile(ctx context.Context, fileID string) (LibraryFileSnapshot, bool, error) {
	found, err := reading(ctx, s, "read library file "+fileID, func(tx *sql.Tx) ([]LibraryFileSnapshot, error) {
		return collect(ctx, tx, scanFile, selectFiles+"WHERE file_id = :id", sql.Named("id", fileID))
	})
	return first(found, err)
}

func (s *Store) MarkLibraryItemBad(
	ctx context.Context, itemID string, bad bool, expectedUpdatedAt, updatedAt time.Time, owed ...OutboxIntent,
) (LibraryItemSnapshot, error) {
	return s.RecordLibraryHealth(ctx, LibraryHealth{
		ItemID: itemID, Bad: bad, ExpectedUpdatedAt: expectedUpdatedAt, UpdatedAt: updatedAt, Owed: owed,
	})
}

func (s *Store) edit(
	ctx context.Context, what, itemID string, expectedUpdatedAt, updatedAt time.Time,
	change func(tx *sql.Tx, item LibraryItemSnapshot, now time.Time) error,
) (LibraryItemSnapshot, error) {
	return writing(ctx, s, what+" library item "+itemID, func(tx *sql.Tx) (LibraryItemSnapshot, error) {
		if err := dated(updatedAt, "update time"); err != nil {
			return LibraryItemSnapshot{}, err
		}
		item, err := mustFindItem(ctx, tx, itemID)
		if err != nil {
			return LibraryItemSnapshot{}, err
		}
		if err = item.expect(expectedUpdatedAt); err != nil {
			return LibraryItemSnapshot{}, err
		}
		if updatedAt, err = item.nextUpdate(updatedAt); err != nil {
			return LibraryItemSnapshot{}, err
		}
		if err = change(tx, item, updatedAt); err != nil {
			return LibraryItemSnapshot{}, err
		}
		return mustFindItem(ctx, tx, itemID)
	})
}

func (s *Store) SwitchLibraryPlacement(
	ctx context.Context, itemID, provider, accountID, torrentID string, expectedUpdatedAt, updatedAt time.Time,
) (LibraryItemSnapshot, error) {
	key := grab.PlacementKey{Provider: provider, AccountID: accountID, ProviderTorrentID: torrentID}
	return s.edit(ctx, "switch", itemID, expectedUpdatedAt, updatedAt,
		func(tx *sql.Tx, item LibraryItemSnapshot, now time.Time) error {
			if !item.holds(key) {
				return &ConflictError{
					entityItem, itemID, fmt.Sprintf("it has no placement %q/%q/%q", provider, accountID, torrentID),
				}
			}
			return activateLibrary(ctx, tx, itemID, key, item.Bad, now)
		})
}

func (i LibraryItemSnapshot) holds(key grab.PlacementKey) bool {
	return slices.ContainsFunc(i.Placements, func(p LibraryPlacementSnapshot) bool { return p.Key == key })
}

func activateLibrary(
	ctx context.Context, tx *sql.Tx, itemID string, key grab.PlacementKey, bad bool, now time.Time,
) error {
	_, err := tx.ExecContext(ctx, `UPDATE library_items SET active_provider = :provider,
			active_account_id = :account, active_torrent_id = :torrent, bad = :bad, updated_at_ns = :now
		WHERE id = :id`,
		sql.Named("provider", key.Provider), sql.Named("account", key.AccountID),
		sql.Named("torrent", key.ProviderTorrentID), sql.Named("bad", bad), sql.Named("now", nanos(now)),
		sql.Named("id", itemID))
	return err
}

func (s *Store) RemoveLibraryPlacement(
	ctx context.Context, itemID string, key grab.PlacementKey, reason string, expectedUpdatedAt, updatedAt time.Time,
) (LibraryItemSnapshot, error) {
	return writing(ctx, s, "remove a placement of library item "+itemID, func(tx *sql.Tx) (LibraryItemSnapshot, error) {
		if err := dated(updatedAt, "update time"); err != nil {
			return LibraryItemSnapshot{}, err
		}
		item, err := mustFindItem(ctx, tx, itemID)
		if err != nil {
			return LibraryItemSnapshot{}, err
		}
		if err = item.expect(expectedUpdatedAt); err != nil {
			return LibraryItemSnapshot{}, err
		}
		if updatedAt, err = item.nextUpdate(updatedAt); err != nil {
			return LibraryItemSnapshot{}, err
		}
		held := slices.ContainsFunc(item.Placements, func(p LibraryPlacementSnapshot) bool { return p.Key == key })
		if !held || item.Active == key {
			return LibraryItemSnapshot{}, &ConflictError{
				entityItem,
				itemID,
				fmt.Sprintf("%q at %q is not a spare placement", key.ProviderTorrentID, key.Bucket()),
			}
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM library_placements WHERE item_id = :id AND provider = :provider
				AND account_id = :account AND provider_torrent_id = :torrent`,
			sql.Named("id", itemID), sql.Named("provider", key.Provider), sql.Named("account", key.AccountID),
			sql.Named("torrent", key.ProviderTorrentID)); err != nil {
			return LibraryItemSnapshot{}, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE library_items SET updated_at_ns = :now WHERE id = :id",
			sql.Named("now", nanos(updatedAt)), sql.Named("id", itemID)); err != nil {
			return LibraryItemSnapshot{}, err
		}
		if _, err = insertIntent(ctx, tx, OutboxIntent{
			Intent:    grab.DeleteLibraryPlacement(itemID, fmt.Sprintf("remove:%d", nanos(updatedAt)), key, reason),
			CreatedAt: updatedAt,
		}); err != nil {
			return LibraryItemSnapshot{}, err
		}
		return mustFindItem(ctx, tx, itemID)
	})
}

func (s *Store) DeleteLibraryItem(ctx context.Context, itemID string, owed ...OutboxIntent) (bool, error) {
	return writing(ctx, s, "delete library item "+itemID, func(tx *sql.Tx) (bool, error) {
		_, found, err := findItem(ctx, tx, itemID)
		if err != nil || !found {
			return false, err
		}
		if err = insertItemIntents(ctx, tx, itemID, owed); err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM library_items WHERE id = :id", sql.Named("id", itemID))
		return err == nil, err
	})
}

func insertItemIntents(ctx context.Context, tx *sql.Tx, itemID string, owed []OutboxIntent) error {
	for _, intent := range owed {
		if intent.Intent.ItemID != itemID {
			return fmt.Errorf("a %s intent belongs to item %q", intent.Intent.Kind, intent.Intent.ItemID)
		}
		if _, err := insertIntent(ctx, tx, intent); err != nil {
			return err
		}
	}
	return nil
}

func findItem(ctx context.Context, tx *sql.Tx, itemID string) (LibraryItemSnapshot, bool, error) {
	return first(loadItems(ctx, tx, selectItems+"WHERE id = :id", sql.Named("id", itemID)))
}

func mustFindItem(ctx context.Context, tx *sql.Tx, itemID string) (LibraryItemSnapshot, error) {
	found, ok, err := findItem(ctx, tx, itemID)
	if err == nil && !ok {
		err = &NotFoundError{entityItem, itemID}
	}
	return found, err
}

func loadItems(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]LibraryItemSnapshot, error) {
	items, err := collect(ctx, tx, scanItem, query, args...)
	if err != nil {
		return nil, err
	}
	for i := range items {
		item := sql.Named("item", items[i].ID)
		if items[i].Files, err = collect(ctx, tx, scanFile,
			selectFiles+"WHERE item_id = :item ORDER BY name", item); err != nil {
			return nil, err
		}
		if items[i].Placements, err = collect(ctx, tx, scanLibraryPlacement, `SELECT item_id, provider, account_id,
				provider_torrent_id, files_json, downloaded_at_ns FROM library_placements
			WHERE item_id = :item ORDER BY provider, account_id`, item); err != nil {
			return nil, err
		}
	}
	return items, nil
}

func scanItem(row scanner) (LibraryItemSnapshot, error) {
	var (
		out                        LibraryItemSnapshot
		provider, account, torrent sql.NullString
		created, updated           int64
	)
	err := row.Scan(&out.ID, &out.Protocol, &out.Name, &out.Category, &out.MountPath, &provider, &account, &torrent,
		&out.NZBMetaID, &out.Bad, &created, &updated)
	out.Active = grab.PlacementKey{
		Provider: provider.String, AccountID: account.String, ProviderTorrentID: torrent.String,
	}
	out.CreatedAt, out.UpdatedAt = instant(created), instant(updated)
	return out, err
}

func scanFile(row scanner) (LibraryFileSnapshot, error) {
	var out LibraryFileSnapshot
	err := row.Scan(&out.ID, &out.ItemID, &out.Name, &out.RelPath, &out.SizeBytes, &out.Deleted)
	return out, err
}

func scanLibraryPlacement(row scanner) (LibraryPlacementSnapshot, error) {
	var (
		out        LibraryPlacementSnapshot
		downloaded int64
	)
	err := row.Scan(&out.ItemID, &out.Key.Provider, &out.Key.AccountID, &out.Key.ProviderTorrentID,
		&out.FilesJSON, &downloaded)
	out.DownloadedAt = instant(downloaded)
	return out, err
}

func upsertItem(ctx context.Context, tx *sql.Tx, params PublishLibraryItemParams) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO library_items (id, protocol, name, category, mount_path,
			active_provider, active_account_id, active_torrent_id, nzb_meta_id, bad, created_at_ns, updated_at_ns)
		VALUES (:id, :protocol, :name, :category, :mount_path, nullif(:provider, ''), nullif(:account, ''),
			nullif(:torrent, ''), :nzb_meta_id, 0, :now, :now)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, category = excluded.category,
			mount_path = excluded.mount_path, active_provider = excluded.active_provider,
			active_account_id = excluded.active_account_id, active_torrent_id = excluded.active_torrent_id,
			nzb_meta_id = excluded.nzb_meta_id, bad = 0, updated_at_ns = excluded.updated_at_ns`,
		sql.Named("id", params.ID), sql.Named("protocol", string(params.Protocol)), sql.Named("name", params.Name),
		sql.Named("category", params.Category), sql.Named("mount_path", params.MountPath),
		sql.Named("provider", params.Active.Provider), sql.Named("account", params.Active.AccountID),
		sql.Named("torrent", params.Active.ProviderTorrentID), sql.Named("nzb_meta_id", params.NZBMetaID),
		sql.Named("now", nanos(params.PublishedAt)))
	return err
}

func replaceFiles(ctx context.Context, tx *sql.Tx, params PublishLibraryItemParams) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM library_files WHERE item_id = :item",
		sql.Named("item", params.ID)); err != nil {
		return err
	}
	for _, file := range params.Files {
		if file.SizeBytes < 0 {
			return fmt.Errorf("file %q has the size %d", file.Name, file.SizeBytes)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO library_files
				(file_id, item_id, name, rel_path, size_bytes, deleted)
			VALUES (:id, :item, :name, :rel_path, :size, :deleted)`,
			sql.Named("id", file.ID), sql.Named("item", params.ID), sql.Named("name", file.Name),
			sql.Named("rel_path", file.RelPath), sql.Named("size", file.SizeBytes),
			sql.Named("deleted", file.Deleted)); err != nil {
			return fmt.Errorf("file %q: %w", file.ID, err)
		}
	}
	return nil
}

func upsertLibraryPlacement(ctx context.Context, tx *sql.Tx, itemID string, placement LibraryPlacement) error {
	files, err := jsonText(placement.FilesJSON, emptyList)
	if err = errors.Join(err, datedIfSet(placement.DownloadedAt, "download time")); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO library_placements
			(item_id, provider, account_id, provider_torrent_id, files_json, downloaded_at_ns)
		VALUES (:item, :provider, :account, :torrent, :files, :downloaded_at)
		ON CONFLICT (item_id, provider, account_id) DO UPDATE SET
			provider_torrent_id = excluded.provider_torrent_id, files_json = excluded.files_json,
			downloaded_at_ns = excluded.downloaded_at_ns`,
		sql.Named("item", itemID), sql.Named("provider", placement.Key.Provider),
		sql.Named("account", placement.Key.AccountID), sql.Named("torrent", placement.Key.ProviderTorrentID),
		sql.Named("files", files), sql.Named("downloaded_at", nanos(placement.DownloadedAt)))
	return err
}
