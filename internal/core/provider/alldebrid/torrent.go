package alldebrid

import (
	"context"
	"encoding/json"
	"net/url"
	"path"
	"strconv"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/provider"
	wire "github.com/sirrobot01/decypharr/pkg/debrid/providers/alldebrid"
)

const (
	statusPath = "/v4.1/magnet/status"

	codeQueued      = 0
	codeReady       = 4
	codeNoPeer      = 7
	codeNoPeerFinal = 15
)

func (c *Client) read(ctx context.Context, id string) (provider.Reading, provider.Fault) {
	reply, fault := c.call(ctx, provider.Get(statusPath, url.Values{"id": {id}}))
	if fault.Failed() {
		return provider.Reading{}, fault
	}
	var found wire.TorrentInfoResponse
	if fault = reply.Decode(&found); fault.Failed() {
		return provider.Reading{}, fault
	}
	for _, magnet := range found.Data.Magnets {
		if strconv.Itoa(magnet.ID) != id {
			continue
		}
		tree := magnet.Files
		out := provider.Reading{
			Progress: provider.Fraction(float64(magnet.Downloaded), float64(magnet.Size)),
			Files:    flatten(tree),
		}
		code := magnet.StatusCode
		if code == codeNoPeer || code == codeNoPeerFinal {
			return c.nudge(ctx, id, out)
		}
		c.restarts.forget(id)
		switch {
		case code == codeQueued:
			out.State = provider.StateQueued
		case code == codeReady:
			out.State = provider.StateDownloaded
			if len(out.Files) == 0 {
				tree, fault = c.files(ctx, id)
				out.Files = flatten(tree)
			}
			out.Incomplete = !linked(tree)
		case code > codeReady:
			out.State, out.Reason = provider.StateRejected, "AllDebrid reports status code "+strconv.Itoa(code)
		default:
			out.State = provider.StateOther
		}
		return out, fault
	}
	return provider.Reading{}, provider.Fault{Kind: provider.FaultMissing, Reason: "AllDebrid lists no such magnet"}
}

func (c *Client) files(ctx context.Context, id string) ([]wire.MagnetFile, provider.Fault) {
	reply, fault := c.call(ctx, provider.PostForm("/v4/magnet/files", url.Values{"id[]": {id}}))
	if fault.Failed() {
		return nil, fault
	}
	var listed struct {
		Data struct {
			Magnets []struct {
				ID    json.Number       `json:"id"`
				Files []wire.MagnetFile `json:"files"`
				Error *apiError         `json:"error"`
			} `json:"magnets"`
		} `json:"data"`
	}
	if fault = reply.Decode(&listed); fault.Failed() {
		return nil, fault
	}
	for _, magnet := range listed.Data.Magnets {
		switch {
		case magnet.ID.String() != id:
		case magnet.Error != nil:
			return nil, magnet.Error.fault()
		default:
			return magnet.Files, provider.Fault{}
		}
	}
	return nil, provider.TransientFault("AllDebrid returned no file list")
}

func linked(tree []wire.MagnetFile) bool {
	if len(tree) == 0 {
		return false
	}
	for _, node := range tree {
		if node.Elements != nil {
			if !linked(node.Elements) {
				return false
			}
			continue
		}
		if node.Link == "" {
			return false
		}
	}
	return true
}

func flatten(tree []wire.MagnetFile) []provider.File {
	var files []provider.File
	var walk func(parent string, entries []wire.MagnetFile)
	walk = func(parent string, entries []wire.MagnetFile) {
		for _, entry := range entries {
			id := strconv.Itoa(len(files))
			full := path.Join(parent, provider.NewFile(id, entry.Name, 0, "").Path)
			if entry.Elements != nil {
				walk(full, entry.Elements)
				continue
			}
			files = append(files, provider.File{ID: id, Path: full, Size: entry.Size, Link: entry.Link})
		}
	}
	walk("", tree)
	provider.AssignNames(files)
	return files
}

func (c *Client) List(ctx context.Context) provider.ListResult {
	reply, fault := c.Exchange(ctx, provider.Get(statusPath, nil))
	switch {
	case fault.Failed():
		return provider.ListFailure(c.Scope(), fault)
	case reply.Unsettled():
		return provider.ListResult{Reason: "the listing was redirected"}
	case reply.NoContent():
		return provider.ListResult{Settled: true}
	}
	var listed wire.TorrentsListResponse
	if fault = classify(reply); !fault.Failed() {
		fault = reply.Decode(&listed)
	}
	if fault.Failed() {
		return provider.ListFailure(c.Scope(), fault)
	}
	if listed.Data.Magnets == nil {
		return provider.ListResult{Reason: "no magnet list"}
	}
	out := provider.ListResult{Settled: true}
	for _, magnet := range listed.Data.Magnets {
		id := strconv.Itoa(magnet.ID)
		if !provider.Named(id) {
			out.Settled, out.Reason = false, "a magnet has no id"
			continue
		}
		listed := provider.ListedTorrent{
			ProviderTorrentID: id, InfoHash: magnet.Hash, Name: provider.SafeName(magnet.Filename, id),
			Size: magnet.Size,
		}
		if magnet.UploadDate > 0 {
			listed.AddedAt = time.Unix(magnet.UploadDate, 0).UTC()
		}
		out.Torrents = append(out.Torrents, listed)
	}
	return out
}
