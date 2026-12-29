package debridlink

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/provider"
)

const (
	listPath = "/seedbox/list"
	pageSize = 100
	maxPages = 500
	percent  = 100

	statusDone           = 100
	statusCheckWaiting   = 1
	statusChecking       = 2
	statusDownloadQueued = 3
)

type torrent struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	HashString      string  `json:"hashString"`
	Status          int     `json:"status"`
	ErrorID         int     `json:"errorId"`
	TotalSize       int64   `json:"totalSize"`
	Created         int64   `json:"created"`
	DownloadPercent float64 `json:"downloadPercent"`
	Files           []struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		DownloadURL string `json:"downloadUrl"`
		Size        int64  `json:"size"`
	} `json:"files"`
}

type torrentPage struct {
	Value []torrent `json:"value"`
}

func (t torrent) reading() provider.Reading {
	files := make([]provider.File, len(t.Files))
	for i, f := range t.Files {
		files[i] = provider.NewFile(f.ID, f.Name, f.Size, f.DownloadURL)
	}
	provider.AssignNames(files)
	out := provider.Reading{Files: files, Progress: provider.Fraction(t.DownloadPercent, percent)}
	switch {
	case t.Status == statusDone || t.DownloadPercent >= percent:
		out.State = provider.StateDownloaded
	case t.ErrorID == 0 && t.DownloadPercent <= 0 &&
		(t.Status == statusCheckWaiting || t.Status == statusChecking || t.Status == statusDownloadQueued):
		out.State = provider.StateQueued
	default:
		out.State = provider.StateDownloading
		if t.ErrorID != 0 {
			out.State = provider.StateOther
		}
	}
	return out
}

func (c *Client) read(ctx context.Context, id string) (provider.Reading, provider.Fault) {
	reply, fault := c.call(ctx, provider.Get(listPath, url.Values{"ids": {id}}))
	if fault.Failed() {
		return provider.Reading{}, fault
	}
	var page torrentPage
	if fault = reply.Decode(&page); fault.Failed() {
		return provider.Reading{}, fault
	}
	for _, found := range page.Value {
		if found.ID == id {
			return found.reading(), provider.Fault{}
		}
	}
	return provider.Reading{}, provider.Fault{Kind: provider.FaultMissing, Reason: "Debrid-Link lists no such torrent"}
}

func (c *Client) List(ctx context.Context) provider.ListResult {
	var out provider.ListResult
	seen := map[string]bool{}
	for page := range maxPages {
		query := url.Values{"page": {strconv.Itoa(page)}, "perPage": {strconv.Itoa(pageSize)}}
		reply, fault := c.Exchange(ctx, provider.Get(listPath, query))
		switch {
		case fault.Failed():
			return provider.ListFailure(c.Scope(), fault)
		case reply.Unsettled():
			out.Reason = "the listing was redirected"
			return out
		case reply.NoContent():
			out.Settled = true
			return out
		}
		var body torrentPage
		if fault = c.classify(reply); !fault.Failed() {
			fault = reply.Decode(&body)
		}
		switch {
		case fault.Failed():
			return provider.ListFailure(c.Scope(), fault)
		case body.Value == nil:
			out.Reason = "no torrent list"
			return out
		case len(body.Value) == 0:
			out.Settled = true
			return out
		}
		fresh := 0
		for _, row := range body.Value {
			if !provider.Named(row.ID) || seen[row.ID] {
				continue
			}
			seen[row.ID], fresh = true, fresh+1
			out.Torrents = append(out.Torrents, provider.ListedTorrent{
				ProviderTorrentID: row.ID, InfoHash: row.HashString, Name: provider.SafeName(row.Name, row.ID),
				Size: row.TotalSize, AddedAt: time.Unix(row.Created, 0).UTC(),
			})
		}
		if fresh == 0 {
			out.Reason = "a page repeated the ones before it"
			return out
		}
	}
	out.Reason = "too many pages"
	return out
}
