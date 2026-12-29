package premiumize

import (
	"cmp"
	"context"
	"net/url"

	"github.com/sirrobot01/decypharr/internal/core/provider"
)

const addPath = "/api/transfer/create"

func (c *Client) Submit(ctx context.Context, request provider.SubmitRequest) provider.SubmitResult {
	if !request.Submittable() {
		return provider.SubmitResult{}
	}
	if !request.DownloadUncached {
		cached, fault := c.cached(ctx, request)
		switch {
		case fault.Failed():
			return c.Refused(fault)
		case !cached:
			return c.NotCached()
		}
	}
	id, fault := c.create(ctx, request)
	switch {
	case fault.Failed():
		return c.Refused(fault)
	case !provider.Named(id):
		return c.Unnamed()
	}
	return c.Accept(c.Added(id), provider.Reading{State: provider.StateQueued})
}

func (c *Client) cached(ctx context.Context, request provider.SubmitRequest) (bool, provider.Fault) {
	link := request.MagnetLink()
	if link == "" {
		return false, provider.TransientFault("the cache cannot be checked without a magnet or info hash")
	}
	reply, fault := c.call(ctx, provider.PostForm("/api/cache/check", url.Values{"items[]": {link}}))
	if fault.Failed() {
		return false, fault
	}
	var body struct {
		Response []bool `json:"response"`
	}
	if fault = reply.Decode(&body); fault.Failed() {
		return false, fault
	}
	if len(body.Response) != 1 {
		return false, provider.TransientFault("Premiumize did not answer the cache check")
	}
	return body.Response[0], provider.Fault{}
}

func (c *Client) create(ctx context.Context, request provider.SubmitRequest) (string, provider.Fault) {
	call := provider.PostForm(addPath, url.Values{"src": {request.MagnetLink()}})
	if len(request.TorrentBytes) > 0 {
		var fault provider.Fault
		call, fault = provider.PostFile(addPath, provider.Upload{
			Field: "src", Filename: cmp.Or(request.Name, "upload") + ".torrent", Content: request.TorrentBytes,
		})
		if fault.Failed() {
			return "", fault
		}
	}
	reply, fault := c.Exchange(ctx, call)
	if fault.Failed() {
		return "", fault
	}
	if fault = classify(reply); fault.Failed() {
		return "", submitFault(reply, fault)
	}
	var body struct {
		ID looseID `json:"id"`
	}
	fault = reply.Decode(&body)
	return string(body.ID), fault
}

func submitFault(reply provider.Reply, fault provider.Fault) provider.Fault {
	var body envelope
	if reply.Decode(&body).Failed() {
		return fault
	}
	switch body.Code {
	case "account_limit_reached", "service_limit_reached":
		return reply.Explain(provider.FaultThrottled, reason(body))
	case "invalid_request", "service_unsupported", "permanent_error":
		return reply.Explain(provider.FaultRejected, reason(body))
	}
	return fault
}
