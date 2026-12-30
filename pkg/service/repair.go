package service

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/library"
)

type RepairState string

const (
	RepairRunning   RepairState = "running"
	RepairCompleted RepairState = "completed"
	RepairFailed    RepairState = "failed"
	RepairCancelled RepairState = "cancelled"

	HealthHealthy = "healthy"
	HealthBroken  = "broken"

	stageProbing  = "probing"
	keptRuns      = 50
	noKnownReason = "marked broken"
)

var (
	ErrRepairRunning   = runtime.ErrRepairRunning
	ErrNoRepairRunning = errors.New("no repair run is running")
	ErrNoItem          = errors.New("the library has no such item")
)

type RepairStats struct {
	Checked   int `json:"checked"`
	Broken    int `json:"broken"`
	Missing   int `json:"missing"`
	Unknown   int `json:"unknown"`
	Recovered int `json:"recovered"`
	Switched  int `json:"switched"`
}

type RepairRun struct {
	ID          string               `json:"id"`
	Trigger     store.SightingSource `json:"trigger"`
	Status      RepairState          `json:"status"`
	Stage       string               `json:"stage,omitempty"`
	StartedAt   time.Time            `json:"started_at"`
	CompletedAt time.Time            `json:"completed_at,omitzero"`
	Stats       RepairStats          `json:"stats"`
	Tripped     []string             `json:"tripped,omitempty"`
	Error       string               `json:"error,omitempty"`
}

type RepairStatus struct {
	Enabled      bool           `json:"enabled"`
	Interval     string         `json:"interval"`
	ActiveRun    *RepairRun     `json:"active_run"`
	LastRun      *RepairRun     `json:"last_run"`
	HealthCounts map[string]int `json:"health_counts"`
}

type BrokenFile struct {
	FileID    string            `json:"file_id"`
	FileName  string            `json:"file_name"`
	Size      int64             `json:"size"`
	Reason    string            `json:"reason"`
	Arr       string            `json:"arr"`
	Delivery  store.IntentState `json:"delivery"`
	LastError string            `json:"last_error,omitempty"`
}

type ItemHealth struct {
	EntryName     string       `json:"entry_name"`
	ItemID        string       `json:"item_id"`
	Protocol      string       `json:"protocol"`
	Category      string       `json:"category"`
	Provider      string       `json:"provider"`
	Status        string       `json:"status"`
	FileCount     int          `json:"file_count"`
	BrokenCount   int          `json:"broken_count"`
	FailureReason string       `json:"failure_reason,omitempty"`
	UpdatedAt     time.Time    `json:"updated_at"`
	BrokenFiles   []BrokenFile `json:"broken_files,omitempty"`
}

type repairLog struct {
	mu   sync.Mutex
	runs []RepairRun
}

func newRepairRun(run runtime.RepairRun) RepairRun {
	return RepairRun{
		ID: run.ID, Trigger: run.Source, Status: RepairRunning, Stage: stageProbing, StartedAt: run.StartedAt,
	}
}

func (l *repairLog) record(run runtime.RepairRun, report runtime.RepairReport, err error, now time.Time) {
	ended := newRepairRun(run)
	ended.Status, ended.Stage, ended.CompletedAt, ended.Tripped = RepairCompleted, "", now, report.Tripped
	ended.Stats = RepairStats{
		Checked: report.Checked, Broken: len(report.Broken), Missing: len(report.Missing),
		Unknown: len(report.Unknown), Recovered: len(report.Recovered), Switched: len(report.Switched),
	}
	switch {
	case errors.Is(err, context.Canceled):
		ended.Status = RepairCancelled
	case err != nil:
		ended.Status, ended.Error = RepairFailed, err.Error()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.runs = append([]RepairRun{ended}, l.runs[:min(len(l.runs), keptRuns-1)]...)
}

func (l *repairLog) view() []RepairRun {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.runs)
}

func (s *Service) StartRepair(itemIDs ...string) (string, error) {
	reserved, err := s.Runtime.ReserveRepair(store.SightingManual)
	if err != nil {
		return "", err
	}
	if err = s.background.Go("repair", func(ctx context.Context) error {
		_, failure := reserved.Run(ctx, itemIDs...)
		if errors.Is(failure, context.Canceled) {
			return nil
		}
		return failure
	}); err != nil {
		reserved.Release()
		return "", err
	}
	return reserved.ID(), nil
}

func (s *Service) StopRepair() error {
	if !s.Runtime.CancelRepair() {
		return ErrNoRepairRunning
	}
	return nil
}

func (s *Service) RepairRuns() []RepairRun {
	return s.repairs.view()
}

func (s *Service) RepairStatus() RepairStatus {
	cfg := s.booted.Repair
	out := RepairStatus{
		Enabled: cfg.Enabled, Interval: cfg.Interval,
		HealthCounts: map[string]int{HealthHealthy: 0, HealthBroken: 0},
	}
	if active, running := s.Runtime.ActiveRepair(); running {
		shown := newRepairRun(active)
		out.ActiveRun = &shown
	}
	runs := s.repairs.view()
	if len(runs) > 0 {
		out.LastRun = &runs[0]
	}
	for _, entry := range s.Library.All() {
		out.HealthCounts[healthName(entry.Bad)]++
	}
	return out
}

func healthName(bad bool) string {
	if bad {
		return HealthBroken
	}
	return HealthHealthy
}

func (s *Service) FindItem(name string) (*library.Entry, bool) {
	if entry, found := s.Library.EntryByFolder(name); found {
		return entry, true
	}
	return s.Library.Entry(name)
}

func (s *Service) CheckItem(ctx context.Context, name string) (ItemHealth, error) {
	entry, found := s.FindItem(name)
	if !found {
		return ItemHealth{}, ErrNoItem
	}
	reserved, err := s.Runtime.ReserveRepair(store.SightingManual)
	if err != nil {
		return ItemHealth{}, err
	}
	if _, err = reserved.Run(ctx, entry.ID); err != nil {
		return ItemHealth{}, err
	}
	item, found, err := s.Runtime.LibraryItem(ctx, entry.ID)
	if err != nil {
		return ItemHealth{}, err
	}
	if !found {
		return ItemHealth{}, ErrNoItem
	}
	return s.itemHealth(ctx, library.NewEntry(item))
}

func (s *Service) ItemHealth(ctx context.Context, name string) (ItemHealth, error) {
	entry, found := s.FindItem(name)
	if !found {
		return ItemHealth{}, ErrNoItem
	}
	return s.itemHealth(ctx, entry)
}

func (s *Service) itemHealth(ctx context.Context, entry *library.Entry) (ItemHealth, error) {
	if !entry.Bad {
		return describe(entry, nil), nil
	}
	owed, err := s.reacquires(ctx, entry.ID)
	if err != nil {
		return ItemHealth{}, err
	}
	return describe(entry, owed[entry.ID]), nil
}

func (s *Service) Health(ctx context.Context, status string) ([]ItemHealth, error) {
	var owed map[string]reacquires
	if status != HealthHealthy {
		var err error
		owed, err = s.reacquires(ctx, "")
		if err != nil {
			return nil, err
		}
	}
	out := []ItemHealth{}
	for _, entry := range s.Library.All() {
		if status == "" || healthName(entry.Bad) == status {
			out = append(out, describe(entry, owed[entry.ID]))
		}
	}
	slices.SortFunc(out, func(a, b ItemHealth) int {
		return cmp.Or(cmp.Compare(a.EntryName, b.EntryName), cmp.Compare(a.ItemID, b.ItemID))
	})
	return out, nil
}

type reacquires map[string]store.OutboxIntent

func (s *Service) reacquires(ctx context.Context, itemID string) (map[string]reacquires, error) {
	held, err := s.Runtime.OutboxIntents(ctx, store.OutboxFilter{
		ItemID: itemID, Kinds: []grab.IntentKind{grab.IntentArrReacquire},
	})
	if err != nil {
		return nil, err
	}
	out := map[string]reacquires{}
	for _, owed := range held {
		if owed.Intent.Recovered {
			continue
		}
		files := out[owed.Intent.ItemID]
		if files == nil {
			files = reacquires{}
			out[owed.Intent.ItemID] = files
		}
		files[owed.Intent.FileID] = owed
	}
	return out, nil
}

func describe(entry *library.Entry, owed reacquires) ItemHealth {
	files := entry.LiveFiles()
	out := ItemHealth{
		EntryName: entry.Folder, ItemID: entry.ID, Protocol: string(entry.Protocol), Category: entry.Category,
		Provider: entry.Active.Provider, Status: healthName(entry.Bad), FileCount: len(files),
		UpdatedAt: entry.UpdatedAt,
	}
	if !entry.Bad {
		return out
	}
	for _, file := range files {
		intent, hasIntent := owed[file.ID]
		if !file.Broken && !hasIntent {
			continue
		}
		broken := BrokenFile{
			FileID: file.ID, FileName: file.Name, Size: file.SizeBytes,
			Reason: cmp.Or(file.BrokenReason, intent.Intent.Reason, noKnownReason),
		}
		if hasIntent {
			broken.Arr, broken.Delivery, broken.LastError = intent.Intent.Arr, intent.State, intent.LastError
		}
		out.BrokenFiles = append(out.BrokenFiles, broken)
	}
	out.BrokenCount, out.FailureReason = len(out.BrokenFiles), noKnownReason
	if out.BrokenCount > 0 {
		out.FailureReason = out.BrokenFiles[0].Reason
	}
	return out
}
