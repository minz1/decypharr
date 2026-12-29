package torbox

import (
	"context"
	"net/url"
	"strconv"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/provider"
	wire "github.com/sirrobot01/decypharr/pkg/debrid/providers/torbox"
)

const (
	listPath = "/api/torrents/mylist"
	maxPages = 500
)

func (c *Client) read(ctx context.Context, id int) (provider.Reading, provider.Fault) {
	query := url.Values{"id": {strconv.Itoa(id)}, bypassCache: {queryTrue}}
	reply, fault := c.call(ctx, provider.Get(listPath, query))
	if fault.Failed() {
		return provider.Reading{}, fault
	}
	var found wire.InfoResponse
	if fault = reply.Decode(&found); fault.Failed() {
		return provider.Reading{}, fault
	}
	data := found.Data
	switch {
	case data == nil:
		return provider.Reading{}, provider.Fault{Kind: provider.FaultMissing, Reason: "TorBox holds no such torrent"}
	case data.ID != id:
		return provider.Reading{}, provider.TransientFault("the reply describes another torrent")
	}
	files := make([]provider.File, len(data.Files))
	for i, f := range data.Files {
		link := ""
		if data.DownloadFinished {
			link = linkScheme + strconv.Itoa(id) + "/" + strconv.Itoa(f.ID)
		}
		files[i] = provider.NewFile(strconv.Itoa(f.ID), f.Name, f.Size, link)
	}
	provider.AssignNames(files)
	out := provider.Reading{Files: files, Progress: data.Progress}
	out.State, out.Reason = state(data.DownloadState, data.DownloadFinished)
	return out, provider.Fault{}
}

func state(downloadState string, finished bool) (provider.ReadingState, string) {
	if finished {
		return provider.StateDownloaded, ""
	}
	name, _, _ := strings.Cut(downloadState, "(")
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "queued", "queueddl":
		return provider.StateQueued, ""
	case "completed", "cached", "uploading", "downloaded":
		return provider.StateDownloaded, ""
	case "downloading", "metadl", "forceddl", "checkingdl", "checkingresumedata", "allocating", "moving", "paused",
		"pauseddl", "pausedup", "queuedup", "checkingup", "forcedup", "incomplete", "stalled", "stalleddl":
		return provider.StateDownloading, ""
	case "failed":
		return provider.StateRejected, "TorBox reports the torrent as " + downloadState
	}
	return provider.StateOther, ""
}

func (c *Client) List(ctx context.Context) provider.ListResult {
	var out provider.ListResult
	seen := map[string]bool{}
	offset := 0
	for range maxPages {
		query := url.Values{"offset": {strconv.Itoa(offset)}, bypassCache: {queryTrue}}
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
		var page wire.TorrentsListResponse
		if fault = classify(reply); !fault.Failed() {
			fault = reply.Decode(&page)
		}
		switch {
		case fault.Failed():
			return provider.ListFailure(c.Scope(), fault)
		case page.Data == nil:
			out.Reason = "no rows"
			return out
		case len(*page.Data) == 0:
			out.Settled = true
			return out
		}
		fresh := 0
		for _, row := range *page.Data {
			id := strconv.Itoa(row.ID)
			if !provider.Named(id) || seen[id] {
				continue
			}
			seen[id], fresh = true, fresh+1
			out.Torrents = append(out.Torrents, provider.ListedTorrent{
				ProviderTorrentID: id, InfoHash: row.Hash, Name: provider.SafeName(row.Name, id),
				Size: row.Size, AddedAt: row.CreatedAt,
			})
		}
		if fresh == 0 {
			out.Reason = "a page repeated the ones before it"
			return out
		}
		offset += len(*page.Data)
	}
	out.Reason = "too many pages"
	return out
}
