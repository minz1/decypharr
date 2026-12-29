package debridlink

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
)

const (
	defaultName = "debridlink"
	defaultURL  = "https://debrid-link.com/api/v2"
	floodPause  = time.Hour
)

type Client struct {
	provider.Base
}

func New(config provider.Config) (*Client, error) {
	base, err := provider.NewBase(config, defaultName, defaultURL)
	if err != nil {
		return nil, err
	}
	return &Client{Base: base}, nil
}

type envelope struct {
	Success bool   `json:"success"`
	Error   string `json:"error"`
}

func (c *Client) call(ctx context.Context, request provider.Call) (provider.Reply, provider.Fault) {
	reply, fault := c.Exchange(ctx, request)
	if fault.Failed() {
		return reply, fault
	}
	return reply, c.classify(reply)
}

func (c *Client) classify(reply provider.Reply) provider.Fault {
	fault := reply.Fault()
	if reply.Redirected {
		return fault
	}
	var body envelope
	unread := reply.Decode(&body)
	switch {
	case !unread.Failed() && body.Error != "":
		return c.refusal(body.Error, fault)
	case fault.Failed() || reply.NoContent():
		return fault
	case unread.Failed():
		return unread
	case !body.Success:
		return provider.TransientFault("Debrid-Link reported a failure")
	}
	return provider.Fault{}
}

func (c *Client) refusal(code string, fault provider.Fault) provider.Fault {
	if !fault.Failed() {
		fault = provider.TransientFault("")
	}
	fault.Reason = "Debrid-Link: " + code
	switch code {
	case "badId":
		fault.Kind = provider.FaultMissing
	case "fileNotAvailable":
		fault.Kind = provider.FaultRejected
	case "badToken", "badSign", "expired_token", "notPremium":
		fault.Kind = provider.FaultAccount
	case "floodDetected":
		c.Cooldown(floodPause)
		fault.Kind = provider.FaultTransient
	}
	return fault
}

func (c *Client) Poll(ctx context.Context, placement outcome.PlacementContext) provider.PollResult {
	read := func(ctx context.Context) (provider.Reading, provider.Fault) {
		return c.read(ctx, placement.ProviderTorrentID)
	}
	return c.Observe(ctx, placement, read, c.List)
}

func (c *Client) ResolveLink(
	_ context.Context,
	placement outcome.PlacementContext,
	fileLink string,
) (string, outcome.Observation) {
	if !strings.HasPrefix(fileLink, "https://") && !strings.HasPrefix(fileLink, "http://") {
		return "", outcome.Observation{}
	}
	return c.Resolved(placement, fileLink, provider.Fault{})
}

func (c *Client) DeleteTorrent(ctx context.Context, providerTorrentID string) outcome.Observation {
	return c.Delete(ctx, providerTorrentID, func(ctx context.Context) provider.Fault {
		_, fault := c.call(ctx, provider.Call{
			Method: http.MethodDelete, Path: "/seedbox/" + url.PathEscape(providerTorrentID) + "/remove", Once: true,
		})
		return fault
	})
}
