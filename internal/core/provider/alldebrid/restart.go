package alldebrid

import (
	"context"
	"net/url"
	"sync"

	"github.com/sirrobot01/decypharr/internal/core/provider"
)

const maxRestarts = 3

type restarts struct {
	mu    sync.Mutex
	spent map[string]int
}

func (r *restarts) take(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.spent[id] >= maxRestarts {
		return false
	}
	r.spent[id]++
	return true
}

func (r *restarts) refund(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.spent[id] > 0 {
		r.spent[id]--
	}
}

func (r *restarts) forget(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.spent, id)
}

func (c *Client) nudge(ctx context.Context, id string, quiet provider.Reading) (provider.Reading, provider.Fault) {
	if !c.restarts.take(id) {
		quiet.State, quiet.Reason = provider.StateRejected, "AllDebrid found no peers after restarting the magnet"
		return quiet, provider.Fault{}
	}
	_, fault := c.call(ctx, provider.PostForm("/v4/magnet/restart", url.Values{"id": {id}}))
	if fault.Failed() {
		c.restarts.refund(id)
		if fault.Kind == provider.FaultThrottled {
			fault.Kind = provider.FaultTransient
		}
		return provider.Reading{}, fault
	}
	quiet.State = provider.StateDownloading
	return quiet, provider.Fault{}
}
