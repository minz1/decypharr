package alldebrid

import (
	"context"
	"net/http"
	"net/url"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	wire "github.com/sirrobot01/decypharr/pkg/debrid/providers/alldebrid"
)

const (
	defaultName   = "alldebrid"
	defaultURL    = "https://api.alldebrid.com"
	statusSuccess = "success"
)

type Client struct {
	provider.Base

	restarts restarts
}

func New(config provider.Config) (*Client, error) {
	base, err := provider.NewBase(config, defaultName, defaultURL)
	if err != nil {
		return nil, err
	}
	return &Client{Base: base, restarts: restarts{state: map[string]restartState{}}}, nil
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e apiError) fault() provider.Fault { return provider.Fault{Kind: e.kind(), Reason: e.reason()} }

func (e apiError) reason() string { return "AllDebrid: " + e.Code + " " + e.Message }

func (e apiError) kind() provider.FaultKind {
	switch e.Code {
	case "MAGNET_TOO_MANY_ACTIVE", "MAGNET_TOO_MANY":
		return provider.FaultThrottled
	case "MAGNET_INVALID_URI", "MAGNET_INVALID_FILE", "MAGNET_TOO_LARGE", "MAGNET_MAGNET_TOO_BIG":
		return provider.FaultRejected
	case "AUTH_MISSING_APIKEY", "AUTH_BAD_APIKEY", "AUTH_BLOCKED", "AUTH_USER_BANNED", "MUST_BE_PREMIUM",
		"MAGNET_MUST_BE_PREMIUM":
		return provider.FaultAccount
	case "MAGNET_INVALID_ID":
		return provider.FaultMissing
	}
	return provider.FaultTransient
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
	if reply.Redirected {
		return fault
	}
	var envelope struct {
		Status string    `json:"status"`
		Error  *apiError `json:"error"`
	}
	unread := reply.Decode(&envelope)
	switch {
	case !unread.Failed() && envelope.Error != nil && envelope.Status != statusSuccess:
		return reply.Explain(envelope.Error.kind(), envelope.Error.reason())
	case fault.Failed() || reply.NoContent():
		return fault
	case unread.Failed():
		return unread
	case envelope.Status != statusSuccess:
		return provider.TransientFault("AllDebrid reported a failure")
	}
	return provider.Fault{}
}

func (c *Client) Poll(ctx context.Context, placement outcome.PlacementContext) provider.PollResult {
	read := func(ctx context.Context) (provider.Reading, provider.Fault) {
		return c.read(ctx, placement.ProviderTorrentID)
	}
	result := c.Observe(ctx, placement, read, c.List)
	if result.Observation.Kind() == outcome.ObsConfirmedAbsent {
		c.restarts.forget(placement.ProviderTorrentID)
	}
	return result
}

func (c *Client) ResolveLink(
	ctx context.Context,
	placement outcome.PlacementContext,
	fileLink string,
) (string, outcome.Observation) {
	if !c.Owns(placement) {
		return "", outcome.Observation{}
	}
	reply, fault := c.call(ctx, provider.Get("/v4/link/unlock", url.Values{"link": {fileLink}}))
	var unlocked wire.DownloadLink
	if !fault.Failed() {
		fault = reply.Decode(&unlocked)
	}
	return c.Resolved(placement, unlocked.Data.Link, fault)
}

func (c *Client) DeleteTorrent(ctx context.Context, placement outcome.PlacementContext) outcome.Observation {
	query := url.Values{"id": {placement.ProviderTorrentID}}
	remove := func(ctx context.Context) provider.Fault {
		_, fault := c.call(
			ctx,
			provider.Call{Method: http.MethodGet, Path: "/v4/magnet/delete", Query: query, Once: true},
		)
		return fault
	}
	deleted := c.Delete(ctx, placement, remove, c.List)
	if deleted.Kind() == outcome.ObsConfirmedAbsent {
		c.restarts.forget(placement.ProviderTorrentID)
	}
	return deleted
}
