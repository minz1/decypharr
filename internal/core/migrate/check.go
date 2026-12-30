package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/store"
)

const sqliteDriver = "sqlite"

type itemRow struct {
	protocol  string
	name      string
	category  string
	mountPath string
	nzbMetaID string
	bad       bool
	provider  string
	account   string
	torrent   string
	created   int64
	updated   int64
}

type fileRow struct {
	item                 string
	name                 string
	relPath              string
	size                 int64
	deleted              bool
	broken               bool
	brokenReason         string
	reacquireRequestedAt int64
}

type placementKey struct {
	item     string
	provider string
	account  string
}

type placementRow struct {
	torrent    string
	filesJSON  string
	downloaded int64
}

type contents struct {
	items      map[string]itemRow
	files      map[string]fileRow
	placements map[placementKey]placementRow
}

func newContents() contents {
	return contents{
		items: map[string]itemRow{}, files: map[string]fileRow{}, placements: map[placementKey]placementRow{},
	}
}

func check(ctx context.Context, path string, items []Item) error {
	db, err := openReadOnly(path)
	if err != nil {
		return err
	}
	return errors.Join(verifyDatabase(ctx, db, expected(items)), db.Close())
}

func openReadOnly(path string) (*sql.DB, error) {
	full, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	queryParams := url.Values{"mode": {"ro"}, "_query_only": {"1"}}
	if noSidecars(full) {
		queryParams.Set("immutable", "1")
	}
	if filepath.VolumeName(full) != "" {
		full = "/" + full
	}
	location := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(full),
		RawQuery: queryParams.Encode(),
	}
	return sql.Open(sqliteDriver, location.String())
}

func noSidecars(path string) bool {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

func verifyDatabase(ctx context.Context, db *sql.DB, want contents) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = verifyIdentity(ctx, tx); err != nil {
		return err
	}
	got, err := stored(ctx, tx)
	if err != nil {
		return err
	}
	return errors.Join(
		differences("item", want.items, got.items),
		differences("file", want.files, got.files),
		differences("placement", want.placements, got.placements),
		emptyTables(ctx, tx),
		foreignKeys(ctx, tx),
	)
}

func verifyIdentity(ctx context.Context, tx *sql.Tx) error {
	var version, appID int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read the schema version: %w", err)
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return fmt.Errorf("read the application id: %w", err)
	}
	if version != store.SchemaVersion {
		return fmt.Errorf("schema version %d is not %d", version, store.SchemaVersion)
	}
	if appID != store.ApplicationID {
		return fmt.Errorf("not a decypharr database: application id 0x%x is not 0x%x", appID, store.ApplicationID)
	}
	return nil
}

func differences[K comparable, V comparable](what string, want, got map[K]V) error {
	var failures []error
	if len(want) != len(got) {
		failures = append(failures, fmt.Errorf("the database holds %d %ss, want %d", len(got), what, len(want)))
	}
	keys := slices.SortedFunc(maps.Keys(want), func(a, b K) int {
		return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
	})
	for _, key := range keys {
		row, found := got[key]
		switch {
		case !found:
			failures = append(failures, fmt.Errorf("%s %v is missing", what, key))
		case row != want[key]:
			failures = append(failures, fmt.Errorf("%s %v is %+v, want %+v", what, key, row, want[key]))
		}
	}
	return errors.Join(failures...)
}

func emptyTables(ctx context.Context, tx *sql.Tx) error {
	var grabs, attempts, intents int
	err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM grabs), (SELECT COUNT(*) FROM placements),
		(SELECT COUNT(*) FROM outbox_intents)`).Scan(&grabs, &attempts, &intents)
	if err != nil {
		return err
	}
	if grabs != 0 || attempts != 0 || intents != 0 {
		return fmt.Errorf("the database holds %d grabs, %d grab placements and %d outbox intents, want none",
			grabs, attempts, intents)
	}
	return nil
}

func foreignKeys(ctx context.Context, tx *sql.Tx) error {
	broken := 0
	err := query(ctx, tx, `PRAGMA foreign_key_check`, func(*sql.Rows) error {
		broken++
		return nil
	})
	if err == nil && broken > 0 {
		err = fmt.Errorf("the database has %d rows with a broken foreign key", broken)
	}
	return err
}

func query(ctx context.Context, tx *sql.Tx, statement string, each func(*sql.Rows) error) error {
	rows, err := tx.QueryContext(ctx, statement)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err = each(rows); err != nil {
			return err
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}

func stored(ctx context.Context, tx *sql.Tx) (contents, error) {
	out := newContents()
	err := query(ctx, tx, `SELECT id, protocol, name, category, mount_path, nzb_meta_id, bad,
		COALESCE(active_provider, ''), COALESCE(active_account_id, ''), COALESCE(active_torrent_id, ''),
		created_at_ns, updated_at_ns FROM library_items`, func(rows *sql.Rows) error {
		var id string
		var row itemRow
		err := rows.Scan(&id, &row.protocol, &row.name, &row.category, &row.mountPath, &row.nzbMetaID, &row.bad,
			&row.provider, &row.account, &row.torrent, &row.created, &row.updated)
		out.items[id] = row
		return err
	})
	if err != nil {
		return out, err
	}
	err = query(ctx, tx, `SELECT file_id, item_id, name, rel_path, size_bytes, deleted,
		broken, broken_reason, reacquire_requested_at_ns FROM library_files`,
		func(rows *sql.Rows) error {
			var id string
			var row fileRow
			scanErr := rows.Scan(&id, &row.item, &row.name, &row.relPath, &row.size, &row.deleted,
				&row.broken, &row.brokenReason, &row.reacquireRequestedAt)
			out.files[id] = row
			return scanErr
		})
	if err != nil {
		return out, err
	}
	err = query(ctx, tx, `SELECT item_id, provider, account_id, provider_torrent_id, files_json, downloaded_at_ns
		FROM library_placements`, func(rows *sql.Rows) error {
		var key placementKey
		var row placementRow
		scanErr := rows.Scan(&key.item, &key.provider, &key.account, &row.torrent, &row.filesJSON, &row.downloaded)
		out.placements[key] = row
		return scanErr
	})
	return out, err
}

func unixNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func expected(items []Item) contents {
	out := newContents()
	for _, item := range items {
		params := item.Params
		out.items[params.ID] = itemRow{
			protocol: string(params.Protocol), name: params.Name, category: params.Category,
			mountPath: params.MountPath, nzbMetaID: params.NZBMetaID, bad: item.Bad,
			provider: params.Active.Provider, account: params.Active.AccountID,
			torrent: params.Active.ProviderTorrentID,
			created: unixNanos(params.PublishedAt), updated: unixNanos(item.UpdatedAt),
		}
		for _, file := range params.Files {
			out.files[file.ID] = fileRow{
				item: params.ID, name: file.Name, relPath: file.RelPath,
				size: file.SizeBytes, deleted: file.Deleted, broken: item.Bad && !file.Deleted,
			}
		}
		for _, p := range params.Placements {
			out.placements[placementKey{params.ID, p.Key.Provider, p.Key.AccountID}] =
				placementRow{p.Key.ProviderTorrentID, p.FilesJSON, unixNanos(p.DownloadedAt)}
		}
	}
	return out
}
