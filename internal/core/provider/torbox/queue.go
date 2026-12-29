package torbox

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	wire "github.com/sirrobot01/decypharr/pkg/debrid/providers/torbox"
)

const (
	queuedPrefix     = "queued:"
	queuedHashPrefix = "queued-hash:"
	queuedSkewBefore = 2 * time.Minute
	queuedSkewAfter  = 10 * time.Minute
)

type queuedEntry struct {
	ID        int    `json:"id"`
	Hash      string `json:"hash"`
	CreatedAt string `json:"created_at"`
}

type hashGate struct {
	ch   chan struct{}
	refs int
}

type queuedAdds struct {
	mu    sync.Mutex
	held  map[string]outcome.PlacementContext
	gates map[string]*hashGate
}

func (q *queuedAdds) lock(ctx context.Context, hash string) (func(), error) {
	if hash == "" {
		return func() {}, nil
	}
	key := strings.ToLower(hash)
	q.mu.Lock()
	if q.gates == nil {
		q.gates = map[string]*hashGate{}
	}
	gate, ok := q.gates[key]
	if !ok {
		gate = &hashGate{ch: make(chan struct{}, 1)}
		q.gates[key] = gate
	}
	gate.refs++
	q.mu.Unlock()

	select {
	case gate.ch <- struct{}{}:
		return func() {
			<-gate.ch
			q.releaseGate(key, gate)
		}, nil
	case <-ctx.Done():
		q.releaseGate(key, gate)
		return nil, ctx.Err()
	}
}

func (q *queuedAdds) releaseGate(key string, gate *hashGate) {
	q.mu.Lock()
	defer q.mu.Unlock()
	gate.refs--
	if gate.refs == 0 && q.gates[key] == gate {
		delete(q.gates, key)
	}
}

func (q *queuedAdds) put(hash string, placement outcome.PlacementContext) {
	if hash == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.held[strings.ToLower(hash)] = placement
}

func (q *queuedAdds) get(hash string) (outcome.PlacementContext, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	placement, ok := q.held[strings.ToLower(hash)]
	return placement, ok
}

func (q *queuedAdds) drop(hash string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.held, strings.ToLower(hash))
}

func (q *queuedAdds) dropByID(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for hash, placement := range q.held {
		if placement.ProviderTorrentID == id {
			delete(q.held, hash)
		}
	}
}

func (q *queuedAdds) dropHashIfMatches(hash, id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	key := strings.ToLower(hash)
	placement, ok := q.held[key]
	if ok && (placement.ProviderTorrentID == id || strings.HasPrefix(placement.ProviderTorrentID, queuedPrefix)) {
		delete(q.held, key)
	}
}

func (c *Client) hold(hash string, placement outcome.PlacementContext, fault provider.Fault) provider.SubmitResult {
	c.queued.put(hash, placement)
	return c.Abandon(placement, fault)
}

func (c *Client) stillQueued(ctx context.Context, hash string) (provider.SubmitResult, bool) {
	held, ok := c.queued.get(hash)
	if !ok {
		return provider.SubmitResult{}, false
	}
	known, _ := number(strings.TrimPrefix(held.ProviderTorrentID, queuedPrefix))
	entries, fault := c.queue(ctx)
	if fault.Failed() {
		return c.Abandon(held, fault), true
	}
	for _, entry := range entries {
		if (known > 0 && entry.ID == known) || strings.EqualFold(entry.Hash, hash) {
			held.ProviderTorrentID = queuedPrefix + strconv.Itoa(entry.ID)
			return c.hold(hash, held, queuedFault()), true
		}
	}
	c.queued.drop(hash)
	return provider.SubmitResult{}, false
}

func queuedFault() provider.Fault {
	return provider.Fault{Kind: provider.FaultThrottled, Reason: "TorBox queued the add at the active download limit"}
}

func (c *Client) queue(ctx context.Context) ([]queuedEntry, provider.Fault) {
	query := url.Values{"type": {"torrent"}, bypassCache: {queryTrue}}
	reply, fault := c.call(ctx, provider.Get("/api/queued/getqueued", query))
	if fault.Failed() || reply.NoContent() {
		return nil, fault
	}
	var queued wire.APIResponse[[]queuedEntry]
	if fault = reply.Decode(&queued); fault.Failed() || queued.Data == nil {
		return nil, fault
	}
	return *queued.Data, provider.Fault{}
}

func (c *Client) findQueued(ctx context.Context, hash string) (int, provider.Fault) {
	return c.findQueuedInWindow(ctx, hash, time.Time{})
}

func (c *Client) findQueuedInWindow(ctx context.Context, hash string, addedAt time.Time) (int, provider.Fault) {
	entries, fault := c.queue(ctx)
	for _, entry := range entries {
		if matchesQueued(entry, hash, addedAt) {
			return entry.ID, provider.Fault{}
		}
	}
	return 0, fault
}

func matchesQueued(entry queuedEntry, hash string, addedAt time.Time) bool {
	if hash == "" || !strings.EqualFold(entry.Hash, hash) {
		return false
	}
	if addedAt.IsZero() || entry.CreatedAt == "" {
		return true
	}
	created, err := time.Parse(time.RFC3339, entry.CreatedAt)
	if err != nil {
		return true
	}
	return !created.Before(addedAt.Add(-queuedSkewBefore)) && !created.After(addedAt.Add(queuedSkewAfter))
}

func (c *Client) queueListing(id string, match func(queuedEntry) bool) provider.Lister {
	return func(ctx context.Context) provider.ListResult {
		entries, fault := c.queue(ctx)
		if fault.Failed() {
			return provider.ListFailure(c.Scope(), fault)
		}
		out := provider.ListResult{Settled: true}
		if slices.ContainsFunc(entries, match) {
			out.Torrents = []provider.ListedTorrent{{ProviderTorrentID: id}}
		}
		return out
	}
}

func (c *Client) DeleteTorrent(ctx context.Context, placement outcome.PlacementContext) outcome.Observation {
	id := placement.ProviderTorrentID
	if hash, ok := strings.CutPrefix(id, queuedHashPrefix); ok {
		return c.deleteQueuedHash(ctx, placement, hash)
	}
	raw, queued := strings.CutPrefix(id, queuedPrefix)
	n, ok := number(raw)
	switch {
	case !ok:
		return outcome.Observation{}
	case queued:
		remove := func(ctx context.Context) provider.Fault { return c.withdraw(ctx, n) }
		listing := c.queueListing(id, func(entry queuedEntry) bool { return entry.ID == n })
		deleted := c.Delete(ctx, placement, remove, listing)
		if deleted.Kind() == outcome.ObsConfirmedAbsent {
			c.queued.dropByID(id)
		}
		return deleted
	}
	remove := func(ctx context.Context) provider.Fault { return c.deleteActive(ctx, n) }
	return c.Delete(ctx, placement, remove, c.List)
}

func (c *Client) deleteActive(ctx context.Context, torrentID int) provider.Fault {
	operation := map[string]any{"operation": "delete", "all": false, "torrent_id": torrentID}
	return c.control(ctx, "/api/torrents/controltorrent", operation)
}

func (c *Client) QueuedAdd(infoHash string) string {
	return queuedHashPrefix + strings.ToLower(infoHash)
}

func (c *Client) QueuedHash(providerTorrentID string) (string, bool) {
	hash, ok := strings.CutPrefix(providerTorrentID, queuedHashPrefix)
	return hash, ok && hash != ""
}

func (c *Client) WithdrawQueuedHash(
	ctx context.Context,
	placement outcome.PlacementContext,
) (bool, outcome.Observation) {
	hash, ok := c.QueuedHash(placement.ProviderTorrentID)
	if !ok {
		return false, outcome.Observation{}
	}
	withdrawn := false
	remove := func(ctx context.Context) provider.Fault {
		found, fault := c.findQueuedInWindow(ctx, hash, placement.AddedAt)
		switch {
		case fault.Failed():
			return fault
		case found > 0:
			withdrawFault := c.withdraw(ctx, found)
			if !withdrawFault.Failed() {
				withdrawn = true
			}
			return withdrawFault
		}
		return provider.Fault{Kind: provider.FaultMissing, Reason: "TorBox lists no queued add"}
	}
	listing := c.queueListing(placement.ProviderTorrentID, func(entry queuedEntry) bool {
		return matchesQueued(entry, hash, placement.AddedAt)
	})
	deleted := c.Delete(ctx, placement, remove, listing)
	if deleted.Kind() == outcome.ObsConfirmedAbsent {
		c.queued.dropHashIfMatches(hash, placement.ProviderTorrentID)
	}
	return withdrawn, deleted
}

func (c *Client) deleteQueuedHash(
	ctx context.Context,
	placement outcome.PlacementContext,
	hash string,
) outcome.Observation {
	if hash == "" {
		return outcome.Observation{}
	}
	_, deleted := c.WithdrawQueuedHash(ctx, placement)
	return deleted
}

func (c *Client) withdraw(ctx context.Context, queuedID int) provider.Fault {
	operation := map[string]any{"operation": "delete", "type": "torrent", "queued_id": queuedID}
	return c.control(ctx, "/api/queued/controlqueued", operation)
}

func (c *Client) control(ctx context.Context, path string, operation map[string]any) provider.Fault {
	request, fault := provider.PostJSON(path, operation)
	if !fault.Failed() {
		_, fault = c.call(ctx, request)
	}
	return fault
}
