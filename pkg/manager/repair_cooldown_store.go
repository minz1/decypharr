package manager

import (
	"encoding/json"
	"errors"
	"fmt"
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
	Kind     string    `json:"kind"`
	Key      string    `json:"key"`
	Provider string    `json:"provider"`
	Until    time.Time `json:"until"`
}

func (r cooldownRow) storeKey() (string, error) {
	data, err := json.Marshal([]string{r.Kind, r.Key, r.Provider})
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
	var live, ended []cooldownRow
	err := s.kv.ForEach(func(_ string, value []byte) error {
		var row cooldownRow
		if err := json.Unmarshal(value, &row); err != nil {
			s.logger.Warn().Err(err).Msg("Skipped an unreadable re-insert cooldown row")
			return nil
		}
		switch {
		case row.Kind != rowReinsertRefused:
		case now.Before(row.Until):
			live = append(live, row)
		default:
			ended = append(ended, row)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read cooldown store: %w", err)
	}
	s.remove(ended...)
	return live, nil
}

func (s *cooldownStore) put(rows ...cooldownRow) {
	if s == nil || len(rows) == 0 {
		return
	}
	err := s.apply(rows, func(key string, row cooldownRow) error {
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

func (s *cooldownStore) remove(rows ...cooldownRow) {
	if s == nil || len(rows) == 0 {
		return
	}
	err := s.apply(rows, func(key string, _ cooldownRow) error {
		if err := s.kv.Delete(key); !errors.Is(err, appendstore.ErrKeyNotFound) {
			return err
		}
		return nil
	})
	if err != nil {
		s.logger.Warn().
			Err(err).
			Msg("Failed to drop a re-insert cooldown; a restart may skip the provider until it ends")
	}
}

func (s *cooldownStore) apply(rows []cooldownRow, write func(string, cooldownRow) error) error {
	var failed []error
	for _, row := range rows {
		key, err := row.storeKey()
		if err == nil {
			err = write(key, row)
		}
		failed = append(failed, err)
	}
	failed = append(failed, s.kv.Sync())
	return errors.Join(failed...)
}

func (s *cooldownStore) close() error {
	if s == nil {
		return nil
	}
	return s.kv.Close()
}
