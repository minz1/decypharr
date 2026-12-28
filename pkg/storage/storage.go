package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirrobot01/decypharr/internal/kvstore"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/appendstore"
	"google.golang.org/protobuf/proto"

	"github.com/sirrobot01/decypharr/internal/config"
)

const (
	// storeCacheSize is how many records each store keeps decoded in memory.
	storeCacheSize = 5000
	// storeCompactionThreshold is the dead-record ratio that triggers compaction.
	storeCompactionThreshold = 0.5
)

// storeNames lists the databases NewStorage opens, one file each.
func storeNames() []string {
	return []string{"entries", "queue", "items", "repair_state", "repair_runs", "prune"}
}

// legacyStoreNames are buckets from the v1 repair system. They are removed
// on startup so they don't accumulate dead data.
func legacyStoreNames() []string {
	return []string{"repair_jobs", "repair_keys"}
}

type QueueStore interface {
	Put(key string, value []byte, options *appendstore.PutOptions) error
	Get(key string) ([]byte, error)
	Delete(key string) error
	ForEach(fn func(key string, value []byte) error) error
	Sync() error
	Close() error
	DiskSize() int64
}

// Storage handles application persistence using appendstore.
type Storage struct {
	entries     *kvstore.Store
	queue       QueueStore
	entryItems  *kvstore.Store
	repairState *kvstore.Store
	repairRuns  *kvstore.Store
	prune       *kvstore.Store
	dir         string
	logger      zerolog.Logger
	naming      func() config.WebDavFolderNaming

	// stripes serialise read-modify-writes of one library key (LockEntry).
	stripes [entryStripes]sync.Mutex

	invariantViolations atomic.Uint64

	healthCountsMu      sync.Mutex
	healthCounts        map[HealthStatus]int
	healthCountsBuiltAt time.Time
}

func createItemStores(baseDir string, baseOptions appendstore.Options) (map[string]*kvstore.Store, error) {
	items := make(map[string]*kvstore.Store)
	for _, name := range storeNames() {
		path := filepath.Join(baseDir, name+".db")
		store, err := kvstore.Open(path, baseOptions)
		if err != nil {
			for _, it := range items {
				_ = it.Close()
			}
			if errors.Is(err, appendstore.ErrUnsupportedVersion) {
				return nil, fmt.Errorf(
					"the %s database was written by a newer version of Decypharr and this build cannot read it. "+
						"Upgrade Decypharr, or restore the copy saved before the upgrade (a .bak file beside %s): %w",
					name,
					path,
					err,
				)
			}
			return nil, fmt.Errorf("failed to create %s store: %w", name, err)
		}
		items[name] = store
	}
	return items, nil
}

func dropLegacyStores(baseDir string, log zerolog.Logger) {
	for _, name := range legacyStoreNames() {
		path := filepath.Join(baseDir, name+".db")
		if _, err := os.Stat(path); err == nil {
			if removeAllErr := os.RemoveAll(path); removeAllErr != nil {
				log.Warn().Err(removeAllErr).Str("path", path).Msg("Failed to remove legacy repair bucket")
			} else {
				log.Info().Str("path", path).Msg("Removed legacy repair bucket")
			}
		}
	}
}

// Options configures NewStorage.
type Options struct {
	// FolderNaming returns the folder naming scheme that names entries in
	// the name index. It is read on every write, so a live configuration
	// change applies to later writes. Nil means the default scheme.
	FolderNaming func() config.WebDavFolderNaming
	// Logger receives background-operation and migration messages.
	Logger    zerolog.Logger
	WrapQueue func(QueueStore) QueueStore
}

// NewStorage opens (creating if needed) the stores under dbPath.
func NewStorage(dbPath string, opts Options) (*Storage, error) {
	dbPath = filepath.Clean(dbPath)
	if err := os.MkdirAll(dbPath, 0o750); err != nil {
		return nil, fmt.Errorf("failed to create db directory: %w", err)
	}

	log := opts.Logger

	dropLegacyStores(dbPath, log)

	baseOptions := appendstore.Options{
		CacheSize:           storeCacheSize,
		SyncInterval:        time.Second,
		CompactionThreshold: storeCompactionThreshold,
		AutoCompact:         true,
		IndexedFields:       []string{attributeCategory, attributeProvider, attributeStatus},
		OnError: func(err error) {
			log.Warn().Err(err).Msg("Storage background operation failed")
		},
		// appendstore keeps the pre-upgrade copy; surface where it landed,
		// because that file is the only way back to an older Decypharr.
		OnMigrate: func(info appendstore.MigrationInfo) error {
			log.Warn().
				Str("database", info.Path).
				Uint32("from_version", info.FromVersion).
				Uint32("to_version", info.ToVersion).
				Str("backup", info.Backup).
				Msg("Upgrading database format. Older Decypharr versions cannot read it — restore the backup to downgrade")
			return nil
		},
	}

	itemStores, err := createItemStores(dbPath, baseOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to create item stores: %w", err)
	}

	var queue QueueStore = itemStores["queue"]
	if opts.WrapQueue != nil {
		queue = opts.WrapQueue(queue)
	}

	s := &Storage{
		entries:     itemStores["entries"],
		queue:       queue,
		entryItems:  itemStores["items"],
		repairState: itemStores["repair_state"],
		repairRuns:  itemStores["repair_runs"],
		prune:       itemStores["prune"],
		dir:         dbPath,
		logger:      log,
		naming:      opts.FolderNaming,
	}

	if count, migrateMetadataErr := s.MigrateMetadata(); migrateMetadataErr != nil {
		log.Warn().Err(migrateMetadataErr).Msg("Metadata migration failed")
	} else if count > 0 {
		log.Info().Int("count", count).Msg("Migrated entry metadata to new format")
	}
	backfilled, backfillErr := s.BackfillAddedOn()
	if backfillErr != nil {
		log.Warn().Err(backfillErr).Msg("Added-on time backfill incomplete; the next start retries it")
	}
	if backfilled > 0 {
		log.Info().Int("count", backfilled).Msg("Gave a stored added-on time to entries without one")
	}

	return s, nil
}

// folderNaming is the naming scheme for the name index.
func (s *Storage) folderNaming() config.WebDavFolderNaming {
	if s.naming == nil {
		return ""
	}
	return s.naming()
}

func (s *Storage) Close() error {
	var errs []error
	stores := []*kvstore.Store{s.entries, s.entryItems, s.repairState, s.repairRuns, s.prune}
	for _, store := range stores {
		if store == nil {
			continue
		}
		if err := store.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.queue != nil {
		if err := s.queue.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("errors closing storage: %v", errs)
	}
	return nil
}

// DiskSize returns the total on-disk size of all stores (O(1), no filesystem walk).
func (s *Storage) DiskSize() int64 {
	var size int64
	for _, store := range []*kvstore.Store{s.entries, s.entryItems, s.repairState, s.repairRuns, s.prune} {
		if store != nil {
			size += store.DiskSize()
		}
	}
	if s.queue != nil {
		size += s.queue.DiskSize()
	}
	return size
}

// SaveMigrationStatus saves the system migration status.
func (s *Storage) SaveMigrationStatus(status *SystemMigrationStatus) error {
	pb := SystemMigrationStatusToProto(status)
	data, err := proto.Marshal(pb)
	if err != nil {
		return err
	}
	return s.entries.Put("__migration_status__", data, nil)
}

// GetMigrationStatus retrieves the system migration status.
func (s *Storage) GetMigrationStatus() (*SystemMigrationStatus, error) {
	data, err := s.entries.Get("__migration_status__")
	if err != nil {
		return nil, err
	}
	var pb SystemMigrationStatusProto
	if unmarshalErr := proto.Unmarshal(data, &pb); unmarshalErr != nil {
		return nil, unmarshalErr
	}
	return ProtoToSystemMigrationStatus(&pb), nil
}
