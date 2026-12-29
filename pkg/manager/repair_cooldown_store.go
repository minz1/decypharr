package manager

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/appendstore"

	"github.com/sirrobot01/decypharr/internal/kvstore"
)

const cooldownFileName = "observations.db"

const rowReinsertRefused = "reinsert_refused"

const (
	cooldownCacheSize           = 256
	cooldownCompactionThreshold = 0.5
	cooldownSyncInterval        = time.Second
)

type cooldownRow struct {
	Kind      string               `json:"kind"`
	Key       string               `json:"key"`
	Providers map[string]time.Time `json:"providers"`
}

func (r cooldownRow) storeKey() (string, error) {
	data, err := json.Marshal([]string{r.Kind, r.Key})
	if err != nil {
		return "", fmt.Errorf("encode cooldown key: %w", err)
	}
	return string(data), nil
}

type cooldownStore struct {
	kv     *kvstore.Store
	logger zerolog.Logger
}

func openCooldownStore(path string, logger zerolog.Logger) (*cooldownStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("create cooldown store directory: %w", err)
	}
	store, err := kvstore.Open(path, appendstore.Options{
		CacheSize:           cooldownCacheSize,
		SyncInterval:        cooldownSyncInterval,
		CompactionThreshold: cooldownCompactionThreshold,
		AutoCompact:         true,
	})
	if err != nil {
		return nil, fmt.Errorf("open cooldown store: %w", err)
	}
	return &cooldownStore{kv: store, logger: logger}, nil
}

func (s *cooldownStore) load(now time.Time) ([]cooldownRow, error) {
	var live []cooldownRow
	var ended []string
	err := s.kv.ForEach(func(key string, value []byte) error {
		var row cooldownRow
		if err := json.Unmarshal(value, &row); err != nil {
			s.logger.Warn().Err(err).Msg("Skipped an unreadable re-insert cooldown row")
			return nil
		}
		if row.Kind != rowReinsertRefused {
			return nil
		}
		maps.DeleteFunc(row.Providers, func(_ string, until time.Time) bool { return !until.After(now) })
		if len(row.Providers) == 0 {
			ended = append(ended, key)
			return nil
		}
		live = append(live, row)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read cooldown store: %w", err)
	}
	for _, key := range ended {
		s.removeKey(key)
	}
	return live, nil
}

func (s *cooldownStore) put(row cooldownRow) {
	if s == nil {
		return
	}
	err := s.write(row, func(key string) error {
		data, err := json.Marshal(row)
		if err != nil {
			return fmt.Errorf("encode cooldown row: %w", err)
		}
		return s.kv.Put(key, data, nil)
	})
	if err != nil {
		s.logger.Warn().Err(err).Msg("Failed to persist a re-insert cooldown; a restart asks the provider again")
	}
}

func (s *cooldownStore) remove(row cooldownRow) {
	if s == nil {
		return
	}
	key, err := row.storeKey()
	if err != nil {
		s.logger.Warn().
			Err(err).
			Msg("Failed to drop a re-insert cooldown; a restart may skip the provider until it ends")
		return
	}
	s.removeKey(key)
}

func (s *cooldownStore) removeKey(key string) {
	if s == nil {
		return
	}
	delErr := s.kv.Delete(key)
	if errors.Is(delErr, appendstore.ErrKeyNotFound) {
		delErr = nil
	}
	if err := errors.Join(delErr, s.kv.Sync()); err != nil {
		s.logger.Warn().
			Err(err).
			Msg("Failed to drop a re-insert cooldown; a restart may skip the provider until it ends")
	}
}

func (s *cooldownStore) write(row cooldownRow, apply func(key string) error) error {
	key, err := row.storeKey()
	if err != nil {
		return err
	}
	return errors.Join(apply(key), s.kv.Sync())
}

func (s *cooldownStore) close() error {
	if s == nil {
		return nil
	}
	return s.kv.Close()
}
