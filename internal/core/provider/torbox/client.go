package torbox

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	wire "github.com/sirrobot01/decypharr/pkg/debrid/providers/torbox"
)

const (
	defaultName = "torbox"
	defaultURL  = "https://api.torbox.app/v1"
	linkScheme  = "torbox://"
	queryTrue   = "true"
	bypassCache = "bypass_cache"
)

type Client struct {
	provider.Base

	queued queuedAdds
}

func New(config provider.Config) (*Client, error) {
	base, err := provider.NewBase(config, defaultName, defaultURL)
	if err != nil {
		return nil, err
	}
	return &Client{Base: base, queued: queuedAdds{held: map[string]outcome.PlacementContext{}}}, nil
}

func (c *Client) Poll(ctx context.Context, placement outcome.PlacementContext) provider.PollResult {
	id, ok := number(placement.ProviderTorrentID)
	if !ok {
		return provider.PollResult{}
	}
	read := func(ctx context.Context) (provider.Reading, provider.Fault) { return c.read(ctx, id) }
	return c.Observe(ctx, placement, read, c.List)
}

func (c *Client) ResolveLink(
	ctx context.Context,
	placement outcome.PlacementContext,
	fileLink string,
) (string, outcome.Observation) {
	torrentID, fileID, ok := strings.Cut(strings.TrimPrefix(fileLink, linkScheme), "/")
	if !c.Owns(placement) || !ok || torrentID != placement.ProviderTorrentID {
		return "", outcome.Observation{}
	}
	query := url.Values{
		"token": {c.Key()}, "torrent_id": {torrentID}, "file_id": {fileID}, "redirect": {"false"},
	}
	reply, fault := c.call(ctx, provider.Get("/api/torrents/requestdl", query))
	var links wire.DownloadLinksResponse
	if !fault.Failed() {
		fault = reply.Decode(&links)
	}
	link := ""
	if links.Data != nil {
		link = *links.Data
	}
	return c.Resolved(placement, link, fault)
}

func (c *Client) call(ctx context.Context, request provider.Call) (provider.Reply, provider.Fault) {
	reply, fault := c.Exchange(ctx, request)
	if fault.Failed() {
		return reply, fault
	}
	return reply, classify(reply)
}

func classify(reply provider.Reply) provider.Fault {
	fault := reply.Fault()
	var envelope wire.APIResponse[json.RawMessage]
	unread := reply.Decode(&envelope)
	switch {
	case !unread.Failed() && !envelope.Success:
		return envelopeFault(reply, envelope)
	case fault.Failed() || reply.NoContent():
		return fault
	}
	return unread
}

func envelopeFault(reply provider.Reply, envelope wire.APIResponse[json.RawMessage]) provider.Fault {
	code, _ := envelope.Error.(string)
	return reply.Explain(kindOf(code), "TorBox: "+code+" "+envelope.Detail)
}

func kindOf(code string) provider.FaultKind {
	switch code {
	case "ACTIVE_LIMIT", "MONTHLY_LIMIT":
		return provider.FaultThrottled
	case "DOWNLOAD_TOO_LARGE", "BOZO_TORRENT":
		return provider.FaultRejected
	case "BAD_TOKEN", "AUTH_ERROR", "NO_AUTH", "PLAN_RESTRICTED_FEATURE":
		return provider.FaultAccount
	case "ITEM_NOT_FOUND":
		return provider.FaultMissing
	}
	return provider.FaultTransient
}

func number(id string) (int, bool) {
	n, err := strconv.Atoi(id)
	return n, err == nil && n > 0
}
