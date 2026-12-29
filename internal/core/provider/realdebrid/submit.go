package realdebrid

import (
	"context"
	"net/http"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	wire "github.com/sirrobot01/decypharr/pkg/debrid/providers/realdebrid"
)

const maxConversionPolls = 15

type submission struct {
	client    *Client
	request   provider.SubmitRequest
	placement outcome.PlacementContext
	selected  bool
}

func (c *Client) Submit(ctx context.Context, request provider.SubmitRequest) provider.SubmitResult {
	if !request.Submittable() {
		return provider.SubmitResult{}
	}
	id, fault := c.add(ctx, request)
	if fault.Failed() {
		return c.Refused(fault)
	}
	if !provider.Named(id) {
		return c.Unnamed()
	}
	s := &submission{client: c, request: request, placement: c.Added(id)}
	for polls := 1; ; polls++ {
		result, done := s.step(ctx)
		if done || polls >= maxConversionPolls || c.pause(ctx) != nil {
			return result
		}
	}
}

func (c *Client) add(ctx context.Context, request provider.SubmitRequest) (string, provider.Fault) {
	call := provider.PostForm("/torrents/addMagnet", map[string][]string{"magnet": {request.MagnetLink()}})
	if len(request.TorrentBytes) > 0 {
		call = provider.Call{
			Method: http.MethodPut, Path: "/torrents/addTorrent", Body: request.TorrentBytes,
			ContentType: "application/x-bittorrent", Once: true,
		}
	}
	reply, fault := c.call(ctx, call)
	if fault.Failed() {
		return "", fault
	}
	var added wire.AddMagnetSchema
	fault = reply.Decode(&added)
	return added.ID, fault
}

func (s *submission) step(ctx context.Context) (provider.SubmitResult, bool) {
	info, fault := s.client.info(ctx, s.placement.ProviderTorrentID)
	switch {
	case fault.Failed():
		return s.unreadable(fault)
	case info.Status == statusWaitingSelection && !s.selected:
		return s.choose(ctx, info)
	case info.Status == statusWaitingSelection || info.Status == statusMagnetConversion:
		return s.pending(provider.TransientFault("Real-Debrid has not started the torrent yet"))
	}
	return s.client.Judge(s.request, s.placement, reading(info)), true
}

func (s *submission) choose(ctx context.Context, info torrentInfo) (provider.SubmitResult, bool) {
	wanted := s.client.choose(info, s.request.SelectedFiles)
	if len(wanted) == 0 {
		result := s.client.Accept(s.placement, reading(info))
		result.NoAllowedFiles = true
		return result, true
	}
	if fault := s.client.selectFiles(ctx, s.placement.ProviderTorrentID, wanted); fault.Failed() {
		return s.unreadable(fault)
	}
	s.selected = true
	return s.pending(provider.TransientFault("Real-Debrid has not reported the selected files yet"))
}

func (s *submission) keepQueued() bool {
	return s.request.DownloadUncached && len(s.request.SelectedFiles) == 0
}

func (s *submission) pending(fault provider.Fault) (provider.SubmitResult, bool) {
	if s.keepQueued() {
		return s.client.Accept(s.placement, provider.Reading{State: provider.StateQueued}), true
	}
	return s.client.Abandon(s.placement, fault), false
}

// unreadable decides what a failed status read right after the add means. A refusal ends the submit at once. A
// passing failure or a 404 inside the settle window proves nothing about a torrent the add has named, so the poll
// goes on, and once it runs out the placement is kept when uncached downloads are allowed and no explicit file
// selection was requested: handing it back would delete the torrent over an outage, while keeping an explicit
// selection before Real-Debrid leaves waiting_files_selection would let a later poll select every allowed file.
func (s *submission) unreadable(fault provider.Fault) (provider.SubmitResult, bool) {
	switch fault.Kind {
	case provider.FaultAccount, provider.FaultRejected, provider.FaultThrottled:
		return s.client.Abandon(s.placement, fault), true
	case provider.FaultNone, provider.FaultTransient, provider.FaultMissing:
	}
	if s.keepQueued() {
		return s.client.Accept(s.placement, provider.Reading{State: provider.StateQueued}), false
	}
	return s.client.Abandon(s.placement, fault), false
}
