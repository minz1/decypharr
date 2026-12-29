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
	maxPages    = 500
	totalHeader = "X-Total-Count"
	unknown     = -1
)

type scan struct {
	seen     map[string]bool
	torrents []provider.ListedTorrent
	rows     int
	total    int
	doubt    string
}

func (c *Client) List(ctx context.Context) provider.ListResult {
	s := &scan{seen: map[string]bool{}, total: unknown}
	for range maxPages {
		query := url.Values{"offset": {strconv.Itoa(s.rows)}, "limit": {strconv.Itoa(listLimit)}}
		reply, fault := c.Exchange(ctx, provider.Get("/torrents", query))
		switch {
		case fault.Failed():
			return provider.ListFailure(c.Scope(), fault)
		case reply.Unsettled():
			return provider.ListResult{Torrents: s.torrents, Reason: "the listing was redirected"}
		case reply.NoContent():
			return s.ended(reply.Header.Values(totalHeader))
		}
		var rows []wire.TorrentsResponse
		if fault = classify(reply); !fault.Failed() {
			fault = reply.Decode(&rows)
		}
		if fault.Failed() {
			return provider.ListFailure(c.Scope(), fault)
		}
		if s.add(rows, reply.Header.Values(totalHeader)) {
			return s.result()
		}
	}
	return provider.ListResult{Torrents: s.torrents, Reason: "too many pages"}
}

func (s *scan) add(rows []wire.TorrentsResponse, totals []string) bool {
	if rows == nil {
		s.distrust("no rows")
		return true
	}
	s.count(totals)
	fresh := 0
	for _, row := range rows {
		if row.ID == "" || s.seen[row.ID] {
			s.distrust("an empty or repeated id")
			continue
		}
		s.seen[row.ID], fresh = true, fresh+1
		if provider.Named(row.ID) {
			s.torrents = append(s.torrents, provider.ListedTorrent{
				ProviderTorrentID: row.ID, InfoHash: row.Hash, Name: provider.SafeName(row.Filename, row.ID),
				Size: row.Bytes, AddedAt: row.Added,
			})
		}
	}
	s.rows += len(rows)
	if fresh == 0 || (s.total == unknown && len(rows) < listLimit) {
		return true
	}
	return s.total != unknown && s.rows >= s.total
}

func (s *scan) count(totals []string) {
	if len(totals) != 1 {
		s.distrust("the total count header is missing or repeated")
		return
	}
	total, err := strconv.Atoi(totals[0])
	switch {
	case err != nil || total < 0 || strconv.Itoa(total) != totals[0]:
		s.distrust("the total count is not canonical")
	case s.total != unknown && total != s.total:
		s.distrust("the total count changed between pages")
		s.total = total
	default:
		s.total = total
	}
}

func (s *scan) distrust(reason string) {
	if s.doubt == "" {
		s.doubt = reason
	}
}

func (s *scan) ended(totals []string) provider.ListResult {
	switch {
	case len(totals) > 1:
		s.distrust("the total count header is repeated")
	case len(totals) == 1 && totals[0] != strconv.Itoa(s.rows):
		s.distrust("no content, but the total count says there is more")
	}
	if s.total == unknown {
		s.total = s.rows
	}
	return s.result()
}

func (s *scan) result() provider.ListResult {
	if s.total != s.rows {
		s.distrust("the total count differs from the rows")
	}
	return provider.ListResult{Torrents: s.torrents, Settled: s.doubt == "", Reason: s.doubt}
}
