package realdebrid

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	wire "github.com/sirrobot01/decypharr/pkg/debrid/providers/realdebrid"
)

const (
	defaultName = "realdebrid"
	defaultURL  = "https://api.real-debrid.com/rest/1.0"

	statusTooManyActive = 509

	codeUnknownResource = 7
	codeBadToken        = 8
	codePermission      = 9
	codeAccountLocked   = 14
	codeNotActivated    = 15
	codeTooManyActive   = 21
	codeIPNotAllowed    = 22
	codeTrafficUsedUp   = 23
	codeInfringing      = 35
	codeFairUsage       = 36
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
	reply, fault := c.call(ctx, provider.PostForm("/unrestrict/link", url.Values{"link": {fileLink}}))
	var unrestricted wire.UnrestrictResponse
	if !fault.Failed() {
		fault = reply.Decode(&unrestricted)
	}
	return c.Resolved(placement, unrestricted.Download, fault)
}

func (c *Client) DeleteTorrent(ctx context.Context, providerTorrentID string) outcome.Observation {
	return c.Delete(ctx, providerTorrentID, func(ctx context.Context) provider.Fault {
		_, fault := c.call(ctx, provider.Call{
			Method: http.MethodDelete, Path: "/torrents/delete/" + url.PathEscape(providerTorrentID), Once: true,
		})
		return fault
	})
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
	if !fault.Failed() || reply.Redirected {
		return fault
	}
	var refusal wire.ErrorResponse
	if reply.Decode(&refusal).Failed() {
		refusal = wire.ErrorResponse{}
	}
	if refusal.Error != "" {
		fault.Reason = fmt.Sprintf("HTTP %d: %s", reply.Status, refusal.Error)
	}
	switch refusal.ErrorCode {
	case codeTooManyActive:
		fault.Kind = provider.FaultThrottled
	case codeInfringing:
		fault.Kind = provider.FaultRejected
	case codeBadToken, codePermission, codeAccountLocked, codeNotActivated, codeIPNotAllowed,
		codeTrafficUsedUp, codeFairUsage:
		fault.Kind = provider.FaultAccount
	case codeUnknownResource:
		fault.Kind = provider.FaultMissing
	}
	if reply.Status == statusTooManyActive {
		fault.Kind = provider.FaultThrottled
	}
	return fault
}

func (c *Client) pause(ctx context.Context) error {
	const conversionInterval = 2 * time.Second
	return c.Wait(ctx, conversionInterval)
}
