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
	fault := s.client.selectFiles(ctx, s.placement.ProviderTorrentID, wanted)
	switch {
	case fault.Kind == provider.FaultThrottled:
		return s.client.Abandon(s.placement, fault), true
	case fault.Failed():
		return s.unreadable(fault)
	}
	s.selected = true
	return s.pending(provider.TransientFault("Real-Debrid has not reported the selected files yet"))
}

func (s *submission) pending(fault provider.Fault) (provider.SubmitResult, bool) {
	if s.request.DownloadUncached {
		return s.client.Accept(s.placement, provider.Reading{State: provider.StateQueued}), true
	}
	return s.client.Abandon(s.placement, fault), false
}

func (s *submission) unreadable(fault provider.Fault) (provider.SubmitResult, bool) {
	switch fault.Kind {
	case provider.FaultRejected:
		return s.client.Abandon(s.placement, fault), true
	case provider.FaultAccount:
		result, _ := s.pending(fault)
		return result, true
	case provider.FaultNone, provider.FaultTransient, provider.FaultThrottled, provider.FaultMissing:
	}
	return s.pending(fault)
}
