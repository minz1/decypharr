package premiumize

import (
	"context"
	"net/url"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
)

const (
	defaultName   = "premiumize"
	defaultURL    = "https://www.premiumize.me"
	linkScheme    = "premiumize://"
	statusSuccess = "success"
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
	Status  string `json:"status"`
	Message string `json:"message"`
	Code    string `json:"code"`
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
	var body envelope
	unread := reply.Decode(&body)
	switch {
	case !unread.Failed() && body.Status == "error":
		return reply.Explain(kindOf(body.Code), reason(body))
	case fault.Failed() || reply.NoContent():
		return fault
	case unread.Failed():
		return unread
	case body.Status != statusSuccess:
		return provider.TransientFault("Premiumize reported a failure")
	}
	return provider.Fault{}
}

func reason(body envelope) string { return "Premiumize: " + body.Code + " " + body.Message }

func kindOf(code string) provider.FaultKind {
	switch code {
	case "auth_failed", "authentication_failed", "not_logged_in", "premium_required":
		return provider.FaultAccount
	case "not_found":
		return provider.FaultMissing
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
	ctx context.Context,
	placement outcome.PlacementContext,
	fileLink string,
) (string, outcome.Observation) {
	if !c.Owns(placement) {
		return "", outcome.Observation{}
	}
	if id, stored := strings.CutPrefix(fileLink, linkScheme); stored && id != "" {
		item, fault := c.item(ctx, id)
		return c.Resolved(placement, item.Link, fault)
	}
	if !strings.HasPrefix(fileLink, "https://") && !strings.HasPrefix(fileLink, "http://") {
		return "", outcome.Observation{}
	}
	return c.Resolved(placement, fileLink, provider.Fault{})
}

func (c *Client) DeleteTorrent(ctx context.Context, placement outcome.PlacementContext) outcome.Observation {
	form := url.Values{"id": {placement.ProviderTorrentID}}
	remove := func(ctx context.Context) provider.Fault {
		_, fault := c.call(ctx, provider.PostForm("/api/transfer/delete", form))
		return fault
	}
	return c.Delete(ctx, placement, remove, c.List)
}
