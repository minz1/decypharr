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
		return c.refusal(body.Error, reply)
	case fault.Failed() || reply.NoContent():
		return fault
	case unread.Failed():
		return unread
	case !body.Success:
		return provider.TransientFault("Debrid-Link reported a failure")
	}
	return provider.Fault{}
}

func (c *Client) refusal(code string, reply provider.Reply) provider.Fault {
	if code == "floodDetected" && !reply.Protected() {
		c.Cooldown(floodPause)
	}
	return reply.Explain(kindOf(code), "Debrid-Link: "+code)
}

func kindOf(code string) provider.FaultKind {
	switch code {
	case "badId":
		return provider.FaultMissing
	case "fileNotAvailable":
		return provider.FaultRejected
	case "badToken", "badSign", "expired_token", "notPremium":
		return provider.FaultAccount
	}
	return provider.FaultTransient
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

func (c *Client) DeleteTorrent(ctx context.Context, placement outcome.PlacementContext) outcome.Observation {
	path := "/seedbox/" + url.PathEscape(placement.ProviderTorrentID) + "/remove"
	remove := func(ctx context.Context) provider.Fault {
		_, fault := c.call(ctx, provider.Call{Method: http.MethodDelete, Path: path, Once: true})
		return fault
	}
	return c.Delete(ctx, placement, remove, c.List)
}
