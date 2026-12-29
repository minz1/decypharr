package torbox

import (
	"cmp"
	"context"
	"net/url"
	"strconv"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/provider"
	wire "github.com/sirrobot01/decypharr/pkg/debrid/providers/torbox"
)

const (
	addPath         = "/api/torrents/createtorrent"
	addOnlyIfCached = "add_only_if_cached"
)

func (c *Client) Submit(ctx context.Context, request provider.SubmitRequest) provider.SubmitResult {
	if !request.Submittable() {
		return provider.SubmitResult{}
	}
	if !request.DownloadUncached && request.InfoHash != "" {
		cached, fault := c.cached(ctx, request.InfoHash)
		switch {
		case fault.Kind == provider.FaultAccount:
			return c.Refused(fault)
		case !fault.Failed() && !cached:
			return c.NotCached()
		}
	}
	data, fault := c.create(ctx, request)
	if fault.Failed() {
		return c.Refused(fault)
	}
	var id, queuedID int
	var reportedQueued bool
	for _, item := range data.Data {
		if len(data.Data) == 1 || strings.EqualFold(item.Hash, request.InfoHash) {
			id, queuedID, reportedQueued = cmp.Or(item.TorrentID, item.ID), item.QueuedID, true
			break
		}
	}
	if id > 0 {
		return c.Accept(c.Added(strconv.Itoa(id)), provider.Reading{State: provider.StateQueued})
	}
	if reportedQueued && queuedID == 0 {
		if queuedID, fault = c.findQueued(ctx, request.InfoHash); fault.Failed() {
			return c.Refused(fault)
		}
	}
	if queuedID <= 0 {
		return c.Unnamed()
	}
	return c.Abandon(c.Added(queuedPrefix+strconv.Itoa(queuedID)), provider.Fault{
		Kind: provider.FaultThrottled, Reason: "TorBox queued the add at the active download limit",
	})
}

func (c *Client) cached(ctx context.Context, hash string) (bool, provider.Fault) {
	reply, fault := c.call(ctx, provider.Get("/api/torrents/checkcached", url.Values{"hash": {hash}}))
	if fault.Failed() {
		return false, fault
	}
	var found wire.AvailableResponse
	if fault = reply.Decode(&found); fault.Failed() || found.Data == nil {
		return false, fault
	}
	for key, item := range *found.Data {
		if strings.EqualFold(key, hash) {
			return item.Size > 0, provider.Fault{}
		}
	}
	return false, provider.Fault{}
}

func (c *Client) create(
	ctx context.Context,
	request provider.SubmitRequest,
) (wire.AddMagnetResponse, provider.Fault) {
	var data wire.AddMagnetResponse
	extra := map[string]string{}
	if !request.DownloadUncached {
		extra[addOnlyIfCached] = queryTrue
	}
	var call provider.Call
	var fault provider.Fault
	if len(request.TorrentBytes) > 0 {
		call, fault = provider.PostFile(addPath, provider.Upload{
			Field: "file", Filename: cmp.Or(request.Name, "upload") + ".torrent",
			Content: request.TorrentBytes, Fields: extra,
		})
	} else {
		form := url.Values{"magnet": {request.MagnetLink()}}
		for name, value := range extra {
			form.Set(name, value)
		}
		call = provider.PostForm(addPath, form)
	}
	if fault.Failed() {
		return data, fault
	}
	reply, fault := c.call(ctx, call)
	if fault.Failed() {
		return data, fault
	}
	return data, reply.Decode(&data)
}

func (c *Client) findQueued(ctx context.Context, hash string) (int, provider.Fault) {
	query := url.Values{"type": {"torrent"}, bypassCache: {queryTrue}}
	reply, fault := c.call(ctx, provider.Get("/api/queued/getqueued", query))
	if fault.Failed() {
		return 0, fault
	}
	var queued wire.APIResponse[[]struct {
		ID   int    `json:"id"`
		Hash string `json:"hash"`
	}]
	if fault = reply.Decode(&queued); fault.Failed() || queued.Data == nil || hash == "" {
		return 0, fault
	}
	for _, item := range *queued.Data {
		if strings.EqualFold(item.Hash, hash) {
			return item.ID, provider.Fault{}
		}
	}
	return 0, provider.Fault{}
}
