package realdebrid

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/provider"
)

const (
	statusMagnetConversion = "magnet_conversion"
	statusWaitingSelection = "waiting_files_selection"
	statusQueued           = "queued"
	statusDownloading      = "downloading"
	statusDownloaded       = "downloaded"

	percent = 100
)

type torrentInfo struct {
	ID       string  `json:"id"`
	Filename string  `json:"filename"`
	Bytes    int64   `json:"bytes"`
	Progress float64 `json:"progress"`
	Status   string  `json:"status"`
	Files    []struct {
		ID       int    `json:"id"`
		Path     string `json:"path"`
		Bytes    int64  `json:"bytes"`
		Selected int    `json:"selected"`
	} `json:"files"`
	Links []string `json:"links"`
}

func (c *Client) info(ctx context.Context, id string) (torrentInfo, provider.Fault) {
	reply, fault := c.call(ctx, provider.Get("/torrents/info/"+url.PathEscape(id), nil))
	if fault.Failed() {
		return torrentInfo{}, fault
	}
	var info torrentInfo
	if fault = reply.Decode(&info); fault.Failed() {
		return torrentInfo{}, fault
	}
	if info.ID != id {
		return torrentInfo{}, provider.TransientFault("the reply describes no such torrent")
	}
	return info, provider.Fault{}
}

func (c *Client) read(ctx context.Context, id string) (provider.Reading, provider.Fault) {
	info, fault := c.info(ctx, id)
	if fault.Failed() {
		return provider.Reading{}, fault
	}
	if info.Status != statusWaitingSelection || len(selection(info)) > 0 {
		return reading(info), provider.Fault{}
	}
	wanted := c.choose(info, nil)
	if len(wanted) == 0 {
		out := reading(info)
		out.NoAllowedFiles = true
		return out, provider.Fault{}
	}
	if fault = c.selectFiles(ctx, id, wanted); fault.Failed() {
		return provider.Reading{}, fault
	}
	return reading(info), provider.Fault{}
}

func (c *Client) choose(info torrentInfo, selected []string) []string {
	files := discovered(info)
	var allowed, asked []string
	for _, file := range files {
		if !c.Allows(file) {
			continue
		}
		allowed = append(allowed, file.ID)
		if slices.Contains(selected, file.Name) || slices.Contains(selected, file.Path) {
			asked = append(asked, file.ID)
		}
	}
	if len(asked) > 0 {
		return asked
	}
	return allowed
}

func (c *Client) selectFiles(ctx context.Context, id string, files []string) provider.Fault {
	form := url.Values{"files": {strings.Join(files, ",")}}
	_, fault := c.call(ctx, provider.PostForm("/torrents/selectFiles/"+url.PathEscape(id), form))
	return fault
}

func discovered(info torrentInfo) []provider.File {
	files := make([]provider.File, len(info.Files))
	for i, f := range info.Files {
		files[i] = provider.NewFile(strconv.Itoa(f.ID), f.Path, f.Bytes, "")
	}
	provider.AssignNames(files)
	return files
}

func selection(info torrentInfo) []provider.File {
	all := discovered(info)
	var chosen []provider.File
	for i, file := range all {
		if info.Files[i].Selected == 1 {
			chosen = append(chosen, file)
		}
	}
	return chosen
}

func linked(info torrentInfo) []provider.File {
	chosen := selection(info)
	if len(info.Links) == 1 && len(chosen) > 1 {
		return []provider.File{archive(info, chosen)}
	}
	if len(info.Links) >= len(chosen) {
		for i := range chosen {
			chosen[i].Link = info.Links[i]
		}
	}
	return chosen
}

func archive(info torrentInfo, members []provider.File) provider.File {
	name := provider.SafeName(info.Filename, info.ID) + ".rar"
	out := provider.File{ID: "0", Name: name, Path: name, Size: info.Bytes, Link: info.Links[0], Archive: true}
	for _, member := range members {
		out.Members = append(out.Members, member.Name)
	}
	return out
}

func reading(info torrentInfo) provider.Reading {
	out := provider.Reading{Progress: provider.Fraction(info.Progress, percent)}
	switch info.Status {
	case statusDownloaded:
		out.State, out.Files = provider.StateDownloaded, linked(info)
		return out
	case statusMagnetConversion, statusWaitingSelection, statusQueued:
		out.State = provider.StateQueued
	case statusDownloading, "compressing", "uploading":
		out.State = provider.StateDownloading
	case "error", "magnet_error", "virus", "dead":
		out.State, out.Reason = provider.StateRejected, "Real-Debrid reports the torrent as "+info.Status
	default:
		out.State = provider.StateOther
	}
	if out.Files = selection(info); len(out.Files) == 0 {
		out.Files = discovered(info)
	}
	return out
}
