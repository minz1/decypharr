package realdebrid

import (
	"context"
	"net/url"
	"strconv"

	"github.com/sirrobot01/decypharr/internal/core/provider"
	wire "github.com/sirrobot01/decypharr/pkg/debrid/providers/realdebrid"
)

const (
	listLimit   = 5000
	totalHeader = "X-Total-Count"
)

func (c *Client) List(ctx context.Context) provider.ListResult {
	query := url.Values{"offset": {"0"}, "limit": {strconv.Itoa(listLimit)}}
	reply, fault := c.Exchange(ctx, provider.Get("/torrents", query))
	switch {
	case fault.Failed():
		return provider.ListFailure(c.Scope(), fault)
	case reply.Unsettled():
		return provider.ListResult{Reason: "the listing was redirected"}
	case reply.NoContent():
		return empty(reply.Header.Values(totalHeader))
	}
	var rows []wire.TorrentsResponse
	if fault = classify(reply); !fault.Failed() {
		fault = reply.Decode(&rows)
	}
	if fault.Failed() {
		return provider.ListFailure(c.Scope(), fault)
	}
	out := provider.ListResult{Reason: unproven(rows, reply.Header.Values(totalHeader))}
	out.Settled = out.Reason == ""
	for _, row := range rows {
		if !provider.Named(row.ID) {
			continue
		}
		out.Torrents = append(out.Torrents, provider.ListedTorrent{
			ProviderTorrentID: row.ID, InfoHash: row.Hash, Name: provider.SafeName(row.Filename, row.ID),
			Size: row.Bytes, AddedAt: row.Added,
		})
	}
	return out
}

func empty(totals []string) provider.ListResult {
	if len(totals) > 0 && totals[0] != "0" {
		return provider.ListResult{Reason: "no content, but the total count is not zero"}
	}
	return provider.ListResult{Settled: true}
}

func unproven(rows []wire.TorrentsResponse, totals []string) string {
	if rows == nil {
		return "no rows"
	}
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.ID == "" || seen[row.ID] {
			return "an empty or repeated id"
		}
		seen[row.ID] = true
	}
	if len(totals) != 1 {
		return "the total count header is missing or repeated"
	}
	total, err := strconv.Atoi(totals[0])
	switch {
	case err != nil || total < 0 || strconv.Itoa(total) != totals[0]:
		return "the total count is not canonical"
	case total != len(rows):
		return "the total count differs from the rows"
	case total >= listLimit:
		return "the listing may be truncated"
	}
	return ""
}
