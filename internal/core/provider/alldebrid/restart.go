package alldebrid

import (
	"context"
	"net/url"
	"sync"

	"github.com/sirrobot01/decypharr/internal/core/provider"
)

const maxRestarts = 3

type restartState struct {
	completed int
	inFlight  bool
}

type restartClaim uint8

const (
	restartProceed restartClaim = iota
	restartBusy
	restartExhausted
)

type restarts struct {
	mu    sync.Mutex
	state map[string]restartState
}

func (r *restarts) claim(id string) restartClaim {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == nil {
		r.state = map[string]restartState{}
	}
	st := r.state[id]
	if st.completed >= maxRestarts {
		return restartExhausted
	}
	if st.inFlight {
		return restartBusy
	}
	st.inFlight = true
	r.state[id] = st
	return restartProceed
}

func (r *restarts) finish(id string, succeeded bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.state[id]
	if !ok {
		return
	}
	st.inFlight = false
	if succeeded {
		st.completed++
	}
	if st.completed == 0 && !st.inFlight {
		delete(r.state, id)
		return
	}
	r.state[id] = st
}

func (r *restarts) forget(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.state, id)
}

func (c *Client) nudge(ctx context.Context, id string, quiet provider.Reading) (provider.Reading, provider.Fault) {
	switch c.restarts.claim(id) {
	case restartExhausted:
		quiet.State, quiet.Reason = provider.StateRejected, "AllDebrid found no peers after restarting the magnet"
		return quiet, provider.Fault{}
	case restartBusy:
		quiet.State = provider.StateDownloading
		return quiet, provider.Fault{}
	case restartProceed:
	}
	_, fault := c.call(ctx, provider.PostForm("/v4/magnet/restart", url.Values{"id": {id}}))
	if fault.Failed() {
		c.restarts.finish(id, false)
		if fault.Kind == provider.FaultThrottled {
			fault.Kind = provider.FaultTransient
		}
		return provider.Reading{}, fault
	}
	c.restarts.finish(id, true)
	quiet.State = provider.StateDownloading
	return quiet, provider.Fault{}
}
