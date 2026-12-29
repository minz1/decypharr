package provider

import (
	"context"
	"net/url"
	"slices"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

type Client interface {
	Provider() string
	AccountID() string
	Submit(ctx context.Context, request SubmitRequest) SubmitResult
	Poll(ctx context.Context, placement outcome.PlacementContext) PollResult
	List(ctx context.Context) ListResult
	ResolveLink(ctx context.Context, placement outcome.PlacementContext, fileLink string) (string, outcome.Observation)
	DeleteTorrent(ctx context.Context, placement outcome.PlacementContext) outcome.Observation
}

type SubmitRequest struct {
	InfoHash         string
	Magnet           string
	TorrentBytes     []byte
	Name             string
	Category         string
	DownloadUncached bool
	SelectedFiles    []string
}

func (r SubmitRequest) Clone() SubmitRequest {
	r.TorrentBytes = slices.Clone(r.TorrentBytes)
	r.SelectedFiles = slices.Clone(r.SelectedFiles)
	return r
}

func (r SubmitRequest) Submittable() bool {
	return len(r.TorrentBytes) > 0 || r.MagnetLink() != ""
}

func (r SubmitRequest) MagnetLink() string {
	switch {
	case r.Magnet != "":
		return r.Magnet
	case r.InfoHash == "":
		return ""
	}
	link := "magnet:?xt=urn:btih:" + url.QueryEscape(r.InfoHash)
	if r.Name != "" {
		link += "&dn=" + url.QueryEscape(r.Name)
	}
	return link
}

type SubmitResult struct {
	Observation    outcome.Observation
	Placement      outcome.PlacementContext
	Leftover       outcome.PlacementContext
	ProviderPhase  grab.ProviderPhase
	FilesJSON      string
	NoAllowedFiles bool
}

func (r SubmitResult) Accepted() bool { return r.Placement.Named() }

type PollResult struct {
	Observation    outcome.Observation
	ProviderPhase  grab.ProviderPhase
	FilesJSON      string
	DownloadLinks  []File
	NoAllowedFiles bool
}

type ListedTorrent struct {
	ProviderTorrentID string
	InfoHash          string
	Name              string
	Size              int64
	AddedAt           time.Time
}

type ListResult struct {
	Torrents []ListedTorrent
	Settled  bool
	Failure  outcome.Observation
	Reason   string
}

func (l ListResult) Holds(providerTorrentID string) bool {
	return slices.ContainsFunc(l.Torrents, func(t ListedTorrent) bool {
		return t.ProviderTorrentID == providerTorrentID
	})
}
