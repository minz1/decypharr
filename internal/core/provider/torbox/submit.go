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
	unlock, err := c.queued.lock(ctx, request.InfoHash)
	if err != nil {
		return c.Refused(provider.TransientFault(err.Error()))
	}
	defer unlock()
	if held, blocked := c.stillQueued(ctx, request.InfoHash); blocked {
		return held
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
	item := pick(data, request.InfoHash)
	if fault.Failed() {
		return c.refusedAdd(item, fault)
	}
	return c.startedAdd(ctx, item)
}

type addedItem struct {
	torrentID, id, queuedID int
	hash                    string
	found                   bool
}

func pick(data wire.AddMagnetResponse, hash string) addedItem {
	for _, listed := range data.Data {
		if len(data.Data) == 1 || strings.EqualFold(listed.Hash, hash) {
			return addedItem{
				torrentID: listed.TorrentID, id: listed.ID, queuedID: listed.QueuedID,
				hash: cmp.Or(hash, listed.Hash), found: true,
			}
		}
	}
	return addedItem{}
}

func (c *Client) refusedAdd(item addedItem, fault provider.Fault) provider.SubmitResult {
	if id := cmp.Or(item.torrentID, item.id); id > 0 {
		return c.Abandon(c.Added(strconv.Itoa(id)), fault)
	}
	if item.queuedID > 0 {
		return c.hold(item.hash, c.Added(queuedPrefix+strconv.Itoa(item.queuedID)), fault)
	}
	return c.Refused(fault)
}

func (c *Client) startedAdd(ctx context.Context, item addedItem) provider.SubmitResult {
	if id := cmp.Or(item.torrentID, item.id); id > 0 {
		return c.Accept(c.Added(strconv.Itoa(id)), provider.Reading{State: provider.StateQueued})
	}
	queuedID := item.queuedID
	if item.found && queuedID == 0 {
		found, fault := c.findQueued(ctx, item.hash)
		if fault.Failed() && item.hash != "" {
			return c.hold(item.hash, c.Added(queuedHashPrefix+strings.ToLower(item.hash)), fault)
		}
		if fault.Failed() {
			return c.Refused(fault)
		}
		queuedID = found
	}
	if queuedID <= 0 {
		return c.Unnamed()
	}
	return c.hold(item.hash, c.Added(queuedPrefix+strconv.Itoa(queuedID)), queuedFault())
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
		if !reply.Protected() {
			reply.Decode(&data)
		}
		return data, fault
	}
	return data, reply.Decode(&data)
}
