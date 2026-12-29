package reacquire

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/state"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/arr"
)

// ManagedFile is the stable Decypharr-side identity used by the arr.Arr index.
type ManagedFile struct {
	EntryID     string `json:"entry_id"`
	EntryName   string `json:"entry_name"`
	EntryFolder string `json:"entry_folder"`
	FileID      string `json:"file_id"`
	FileName    string `json:"file_name"`
	FileSize    int64  `json:"file_size"`
	DownloadID  string `json:"download_id"`
}

// ManagedCatalog exposes managed files without coupling pkg/arr to storage.
// A non-empty entry ID must return only that entry's files: a targeted index
// runs after every completed download and must not walk the whole library.
// The catalog is not scoped to an Arr; the library symlink decides which Arr
// owns a managed file.
type ManagedCatalog interface {
	ListManagedFiles(ctx context.Context, entryID string) ([]ManagedFile, error)
}

type bindingWriter interface {
	UpsertBinding(Binding) error
	ReplaceArrGeneration(string, uint64, []Binding) error
	Generation(arrName string) uint64
	BindingOwner(entryID, fileID string) (string, bool)
}

type indexRequest struct {
	arrName string
	entryID string
	attempt int
	version uint64
	// lateWaited marks a request that already spent the webhook's outer bound.
	lateWaited bool
}

func (r indexRequest) key() string { return r.arrName + "\x00" + r.entryID }

type Indexer struct {
	g           *task.Group
	arrs        *arr.Service
	catalog     ManagedCatalog
	writer      bindingWriter
	managedRoot string
	logger      zerolog.Logger

	wake    chan struct{}
	queue   []indexRequest
	pending map[string]struct{}
	covered map[string]uint64
	waits   map[string]chan struct{}
	mu      sync.Mutex
	// lifecycleMu guards state, and is held while a request is appended, so no request is queued once the loop
	// has left.
	lifecycleMu        sync.Mutex
	state              indexerState
	generationSequence atomic.Uint64
	requestSequence    atomic.Uint64
}

// targetedIndexAttempts is how many delayed retries an index request gets
// before a targeted request is promoted to a full refresh of its Arr.
const (
	targetedIndexAttempts = 10
	// targetedIndexSteadyDelay is the retry interval once the ramp is over.
	targetedIndexSteadyDelay = 30 * time.Second
)

// NewIndexer builds the indexer. managedRoot is the mount directory that holds
// every entry folder; library symlinks that point outside it are not managed by
// Decypharr and are skipped.
func NewIndexer(
	g *task.Group,
	arrs *arr.Service,
	catalog ManagedCatalog,
	writer bindingWriter,
	managedRoot string,
	log zerolog.Logger,
) *Indexer {
	return &Indexer{
		g:           g,
		arrs:        arrs,
		catalog:     catalog,
		writer:      writer,
		managedRoot: managedRoot,
		logger:      log,
		wake:        make(chan struct{}, 1),
		pending:     make(map[string]struct{}),
		covered:     make(map[string]uint64),
	}
}

// Start runs the loop as a task of the indexer's group; the indexer runs until the group stops.
func (i *Indexer) Start(_ context.Context) error {
	if i == nil || i.arrs == nil || i.catalog == nil || i.writer == nil {
		return fmt.Errorf("arr indexer is not configured")
	}
	i.lifecycleMu.Lock()
	defer i.lifecycleMu.Unlock()
	switch i.state {
	case indexerRunning:
		return nil
	case indexerStopped:
		return errIndexerClosed
	case indexerConstructed:
	}
	if err := i.g.Go("loop", func(ctx context.Context) error {
		defer i.loopExited()
		i.run(ctx)
		return nil
	}); err != nil {
		i.moveLocked(indexerStopped)
		return errIndexerClosed
	}
	i.moveLocked(indexerRunning)
	i.enqueueLocked(indexRequest{})
	return nil
}

var errIndexerClosed = errors.New("arr indexer is closed")

// moveLocked moves the indexer to state to when indexerSuccessors allows it. The caller holds lifecycleMu.
func (i *Indexer) moveLocked(to indexerState) {
	if state.Legal(indexerSuccessors, i.state, to) {
		i.state = to
	}
}

// loopExited is the loop task's last act: from now on no request is queued.
func (i *Indexer) loopExited() {
	i.lifecycleMu.Lock()
	defer i.lifecycleMu.Unlock()
	i.moveLocked(indexerStopped)
}

// Close stops the indexer's group and waits for it. It is for callers outside the manager, which lets the group
// stop on its own; it must not be called from a task of the group (it would wait for itself).
func (i *Indexer) Close() {
	if i == nil {
		return
	}
	i.g.Close()
	<-i.g.Done()
}

func (i *Indexer) Refresh() bool {
	return i.enqueue(indexRequest{})
}

func (i *Indexer) ReindexEntry(arrName, entryID string) bool {
	arrName = strings.TrimSpace(arrName)
	entryID = strings.TrimSpace(entryID)
	if arrName == "" || entryID == "" {
		return false
	}
	if i != nil && i.arrs != nil {
		if _, ok := i.arrs.Get(arrName); !ok {
			i.logger.Debug().Str("arr", arrName).Str("entry_id", entryID).
				Msg("Targeted Arr index skipped: the category is not an Arr")
			return false
		}
	}
	return i.enqueue(indexRequest{
		arrName: arrName,
		entryID: entryID,
		version: i.requestSequence.Add(1),
	})
}

func (i *Indexer) enqueue(request indexRequest) bool {
	if i == nil {
		return false
	}
	i.lifecycleMu.Lock()
	defer i.lifecycleMu.Unlock()
	return i.enqueueLocked(request)
}

// enqueueLocked queues request while the indexer is running and its group is not stopping, and reports whether it
// did. The group's context is read as well as the state: the group cancels before the loop has left and moved the
// state, and nothing may queue in between. The caller holds lifecycleMu.
func (i *Indexer) enqueueLocked(request indexRequest) bool {
	if i.state != indexerRunning || i.g.Context().Err() != nil {
		return false
	}
	key := request.key()
	i.mu.Lock()
	if _, exists := i.pending[key]; exists {
		i.mu.Unlock()
		return true
	}
	i.pending[key] = struct{}{}
	i.queue = append(i.queue, request)
	i.mu.Unlock()

	select {
	case i.wake <- struct{}{}:
	default:
	}
	return true
}

func (i *Indexer) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-i.wake:
			for {
				request, ok := i.nextRequest()
				if !ok {
					break
				}
				i.handle(ctx, request)
				if ctx.Err() != nil {
					return
				}
			}
		}
	}
}

func (i *Indexer) nextRequest() (indexRequest, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.queue) == 0 {
		return indexRequest{}, false
	}
	request := i.queue[0]
	i.queue[0] = indexRequest{}
	i.queue = i.queue[1:]
	delete(i.pending, request.key())
	return request, true
}

func (i *Indexer) handle(ctx context.Context, request indexRequest) {
	if request.arrName == "" {
		i.handleRefresh(ctx, request)
		return
	}
	if request.entryID == "" {
		i.handleArrRefresh(ctx, request)
		return
	}
	if i.coveredByRefresh(request) {
		return
	}

	instance, ok := i.arrs.Get(request.arrName)
	if !ok {
		i.logger.Debug().Str("arr", request.arrName).Msg("Targeted Arr index skipped: instance not found")
		return
	}
	managed, err := i.catalog.ListManagedFiles(ctx, request.entryID)
	if err == nil {
		var stats matchStats
		stats, err = i.reconcile(ctx, instance, request, managed)
		if err == nil && stats.matched()+stats.foreignOwner > 0 {
			i.mu.Lock()
			i.stopWaitLocked(request.key())
			i.mu.Unlock()
			return
		}
		if err == nil {
			i.retryTargeted(ctx, request, instance.ImportWebhook, false)
			return
		}
	}
	i.logger.Debug().
		Err(err).
		Str("arr", request.arrName).
		Str("entry_id", request.entryID).
		Msg("Targeted Arr index attempt failed")
	i.retryTargeted(ctx, request, instance.ImportWebhook, true)
}

// handleRefresh reconciles every Sonarr and Radarr instance against one read of
// the managed catalog. The catalog is the same for all of them, and walking the
// whole entry store once per Arr is the expensive half of a refresh.
func (i *Indexer) handleRefresh(ctx context.Context, request indexRequest) {
	coverThrough := i.requestSequence.Load()
	managed, err := i.catalog.ListManagedFiles(ctx, "")
	if err != nil {
		i.logger.Warn().Err(err).Msg("Arr index reconciliation failed: cannot read managed files")
		i.retryBackoff(ctx, request)
		return
	}

	failed := false
	indexed, arrs := 0, 0
	for _, instance := range i.arrs.All() {
		if instance.Type == arr.Others {
			instance.Type = i.arrs.ResolveType(ctx, instance.Name)
		}
		if instance.Type != arr.Sonarr && instance.Type != arr.Radarr {
			continue
		}
		started := time.Now()
		stats, reconcileErr := i.reconcile(ctx, instance, indexRequest{}, managed)
		if reconcileErr != nil {
			failed = true
			i.logger.Warn().Err(reconcileErr).Str("arr", instance.Name).Msg("Arr index reconciliation failed")
			continue
		}
		indexed += stats.matched()
		arrs++
		i.markCovered(instance.Name, coverThrough)
		stats.fields(i.logger.Info()).
			Str("arr", instance.Name).
			Dur("took", time.Since(started)).
			Msg("Indexed Arr library")
	}
	// managed_files counts the whole store, so only a total over every Arr says
	// how much of it a library actually claims. The rest is not an error: an
	// entry no Arr imported is still mounted and streamable.
	i.logger.Info().
		Int("arrs", arrs).
		Int("managed_files", len(managed)).
		Int("indexed", indexed).
		Int("unclaimed", len(managed)-indexed).
		Msg("Arr index refreshed")
	if failed {
		i.retryBackoff(ctx, request)
	}
}

// handleArrRefresh performs one authoritative full reconciliation for a
// single Arr. Exhausted targeted requests promote to this queue key, so any
// number of them coalesce into one library read and one generation replace.
func (i *Indexer) handleArrRefresh(ctx context.Context, request indexRequest) {
	instance, ok := i.arrs.Get(request.arrName)
	if !ok {
		i.logger.Warn().Str("arr", request.arrName).Msg("Arr index refresh skipped: instance not found")
		return
	}
	if instance.Type == arr.Others {
		instance.Type = i.arrs.ResolveType(ctx, instance.Name)
	}
	if instance.Type != arr.Sonarr && instance.Type != arr.Radarr {
		return
	}

	coverThrough := i.requestSequence.Load()
	managed, err := i.catalog.ListManagedFiles(ctx, "")
	if err == nil {
		started := time.Now()
		var stats matchStats
		stats, err = i.reconcile(ctx, instance, indexRequest{}, managed)
		if err == nil {
			i.markCovered(instance.Name, coverThrough)
			stats.fields(i.logger.Info()).
				Str("arr", instance.Name).
				Dur("took", time.Since(started)).
				Msg("Indexed Arr library")
			return
		}
	}

	i.logger.Warn().Err(err).Str("arr", request.arrName).Msg("Arr index reconciliation failed")
	i.retryBackoff(ctx, request)
}

func (i *Indexer) coveredByRefresh(request indexRequest) bool {
	if request.version == 0 {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return request.version <= i.covered[request.arrName]
}

func (i *Indexer) markCovered(arrName string, version uint64) {
	i.mu.Lock()
	if i.covered == nil {
		i.covered = make(map[string]uint64)
	}
	i.covered[arrName] = max(i.covered[arrName], version)
	i.mu.Unlock()
}

// libraryFor reads the Arr files a reconcile matches against. A targeted index
// narrows the read to the series or movies the entry was imported into: a full
// Sonarr scan lists every series and then costs two requests per series, and it
// used to run again on every backoff attempt.
//
// A targeted request never widens itself to the whole library. If history does
// not name the media or targeted reads keep failing, the retry is eventually
// promoted to a coalesced authoritative refresh for that Arr.
func (i *Indexer) libraryFor(
	ctx context.Context,
	instance arr.Arr,
	request indexRequest,
	managed []ManagedFile,
) ([]arr.LibraryFile, error) {
	if request.entryID == "" {
		return i.arrs.LibraryFiles(ctx, instance.Name)
	}
	mediaIDs := i.targetedMediaIDs(ctx, instance, managed)
	if len(mediaIDs) == 0 {
		return nil, nil
	}
	return i.arrs.LibraryFilesForMedia(ctx, instance.Name, mediaIDs)
}

// targetedMediaIDs resolves the series or movies an entry was imported into,
// from the Arr history of the downloads that produced its managed files. It
// returns nothing when the files carry no download ID or history no longer
// holds the record. The caller retries before promoting to a coalesced refresh.
func (i *Indexer) targetedMediaIDs(ctx context.Context, instance arr.Arr, managed []ManagedFile) []int {
	var downloads []string
	for _, file := range managed {
		if file.DownloadID != "" && !slices.Contains(downloads, file.DownloadID) {
			downloads = append(downloads, file.DownloadID)
		}
	}

	// The webhook can arrive before the arr writes the import to history, so only the history poll waits for it.
	eventType := arr.EventDownloadFolderImported
	if instance.ImportWebhook {
		eventType = ""
	}
	var ids []int
	for _, downloadID := range downloads {
		records, err := i.arrs.DownloadHistory(ctx, instance.Name, downloadID, eventType)
		if err != nil {
			i.logger.Debug().Err(err).
				Str("arr", instance.Name).
				Str("download_id", downloadID).
				Msg("Targeted Arr index could not read download history")
			continue
		}
		for _, record := range records {
			id := record.SeriesID
			if instance.Type == arr.Radarr {
				id = record.MovieID
			}
			if id > 0 && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// retryTargeted waits for the Arr to import the entry, then indexes it again; the import webhook normally ends the wait sooner.
// A failed attempt retries on the poll schedule even with the webhook, which may already have come.
func (i *Indexer) retryTargeted(ctx context.Context, request indexRequest, webhook, failed bool) {
	if ctx.Err() != nil {
		return
	}
	waitForWebhook := webhook && !failed
	delay, ok := importWaitDelay(waitForWebhook, request)
	if !ok {
		event := i.logger.Info()
		if webhook {
			event = i.logger.Warn()
		}
		event.Str("arr", request.arrName).Str("entry_id", request.entryID).Bool("import_webhook", webhook).
			Msg("Arr import not indexed before the wait ran out; refreshing the whole Arr")
		i.enqueue(indexRequest{arrName: request.arrName})
		return
	}
	request.lateWaited = request.lateWaited || waitForWebhook
	i.retry(request, delay)
}

// importWaitDelay with the webhook is one outer bound on waiting for it; without it, the history poll's schedule.
func importWaitDelay(webhook bool, request indexRequest) (time.Duration, bool) {
	if webhook {
		return lateImportWait, !request.lateWaited
	}
	return targetedIndexDelay(request.attempt), request.attempt < targetedIndexAttempts
}

const lateImportWait = 30 * time.Minute

func (i *Indexer) reconcile(
	ctx context.Context,
	instance arr.Arr,
	request indexRequest,
	managed []ManagedFile,
) (matchStats, error) {
	entryID := request.entryID
	library, err := i.libraryFor(ctx, instance, request, managed)
	if err != nil {
		return matchStats{}, err
	}

	generation := i.nextGeneration(instance.Name)
	matches, stats := matchLibraryFiles(library, managed, i.managedRoot)
	bindings := bindingsFromMatches(instance, generation, matches)
	bindings = slices.DeleteFunc(bindings, func(binding Binding) bool {
		owner, ok := i.writer.BindingOwner(binding.EntryID, binding.EntryFileID)
		if ok && owner != instance.Name {
			stats.foreignOwner++
			if binding.Confidence == ConfidenceExactPath {
				stats.matchedFolder--
			} else {
				stats.matchedSize--
			}
			return true
		}
		return false
	})
	if entryID == "" {
		if replaceArrGenerationErr := i.writer.ReplaceArrGeneration(
			instance.Name,
			generation,
			bindings,
		); replaceArrGenerationErr != nil {
			return stats, replaceArrGenerationErr
		}
		return stats, nil
	}
	for _, binding := range bindings {
		if upsertBindingErr := i.writer.UpsertBinding(binding); upsertBindingErr != nil {
			return stats, upsertBindingErr
		}
	}
	return stats, nil
}

// nextGeneration returns a generation newer than any stored for arrName.
// Clock time keeps generations roughly ordered across restarts, but the
// clock can step back, and a generation below the stored one would be
// discarded as superseded on the next load.
func (i *Indexer) nextGeneration(arrName string) uint64 {
	clock := uint64(time.Now().UnixMilli()) + i.generationSequence.Add(1)
	return max(clock, i.writer.Generation(arrName)+1)
}

// retry enqueues request again after delay. A targeted wait ends early when a newer wait or a match for its entry
// supersedes it.
func (i *Indexer) retry(request indexRequest, delay time.Duration) {
	request.attempt++
	key := request.key()
	stop := make(chan struct{})
	if request.entryID != "" {
		i.mu.Lock()
		i.stopWaitLocked(key)
		if i.waits == nil {
			i.waits = make(map[string]chan struct{})
		}
		i.waits[key] = stop
		i.mu.Unlock()
	}
	if err := i.g.Go("retry", func(ctx context.Context) error {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-stop:
		case <-timer.C:
			if i.endWait(request, stop) {
				i.enqueue(request)
			}
		}
		return nil
	}); err != nil {
		i.endWait(request, stop)
		i.logger.Debug().
			Err(err).
			Str("arr", request.arrName).
			Msg("Arr index retry not scheduled: the indexer is stopping")
	}
}

// endWait reports whether stop is still request's pending wait, and clears it.
func (i *Indexer) endWait(request indexRequest, stop chan struct{}) bool {
	if request.entryID == "" {
		return true
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	current := i.waits[request.key()] == stop
	if current {
		delete(i.waits, request.key())
	}
	return current
}

// stopWaitLocked ends the retry pending for key. The caller holds i.mu.
func (i *Indexer) stopWaitLocked(key string) {
	if stop, ok := i.waits[key]; ok {
		close(stop)
		delete(i.waits, key)
	}
}

// targetedIndexDelay is the wait before retry number attempt: a quick ramp
// while the Arr imports, then a steady interval.
func targetedIndexDelay(attempt int) time.Duration {
	ramp := [...]time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second}
	if attempt < len(ramp) {
		return ramp[attempt]
	}
	return targetedIndexSteadyDelay
}

// retryBackoff schedules request's next attempt unless the backoff is exhausted or the indexer is stopping.
func (i *Indexer) retryBackoff(ctx context.Context, request indexRequest) {
	if request.attempt >= targetedIndexAttempts || ctx.Err() != nil {
		return
	}
	i.retry(request, targetedIndexDelay(request.attempt))
}
