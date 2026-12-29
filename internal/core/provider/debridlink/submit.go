package debridlink

import (
	"cmp"
	"context"

	"github.com/sirrobot01/decypharr/internal/core/provider"
)

const addPath = "/seedbox/add"

func (c *Client) Submit(ctx context.Context, request provider.SubmitRequest) provider.SubmitResult {
	if !request.Submittable() {
		return provider.SubmitResult{}
	}
	added, fault := c.add(ctx, request)
	switch {
	case fault.Failed():
		return c.Refused(fault)
	case !provider.Named(added.ID):
		return c.Unnamed()
	}
	return c.Judge(request, c.Added(added.ID), added.reading())
}

func (c *Client) add(ctx context.Context, request provider.SubmitRequest) (torrent, provider.Fault) {
	var call provider.Call
	var fault provider.Fault
	if len(request.TorrentBytes) > 0 {
		call, fault = provider.PostFile(addPath, provider.Upload{
			Field: "file", Filename: cmp.Or(request.Name, "upload") + ".torrent", Content: request.TorrentBytes,
		})
	} else {
		call, fault = provider.PostJSON(addPath, map[string]string{"url": request.MagnetLink()})
	}
	if fault.Failed() {
		return torrent{}, fault
	}
	reply, fault := c.Exchange(ctx, call)
	if fault.Failed() {
		return torrent{}, fault
	}
	if fault = c.classify(reply); fault.Failed() {
		return torrent{}, submitFault(reply, fault)
	}
	var body struct {
		Value *torrent `json:"value"`
	}
	switch fault = reply.Decode(&body); {
	case fault.Failed():
		return torrent{}, fault
	case body.Value == nil:
		return torrent{}, provider.TransientFault("Debrid-Link returned no torrent")
	}
	return *body.Value, provider.Fault{}
}

func submitFault(reply provider.Reply, fault provider.Fault) provider.Fault {
	var body envelope
	if reply.Decode(&body).Failed() {
		return fault
	}
	switch body.Error {
	case "maxTorrent", "maxTransfer", "maxData", "maxDataHost":
		return reply.Explain(provider.FaultThrottled, "Debrid-Link: "+body.Error)
	case "torrentTooBig", "notAddTorrent":
		return reply.Explain(provider.FaultRejected, "Debrid-Link: "+body.Error)
	}
	return fault
}
