package service

import (
	"context"
	"time"

	debridtypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/usenet"
)

const (
	SpeedTestDebrid = "debrid"
	SpeedTestNNTP   = "nntp"
)

type SpeedTestRequest struct {
	Protocol string `json:"protocol"`
	Provider string `json:"provider"`
}

type SpeedTestResponse struct {
	Provider  string  `json:"provider"`
	Protocol  string  `json:"protocol"`
	SpeedMBps float64 `json:"speed_mbps"`
	LatencyMs int64   `json:"latency_ms"`
	BytesRead int64   `json:"bytes_read"`
	TestedAt  string  `json:"tested_at"`
	Error     string  `json:"error,omitempty"`
}

func (s *Service) SpeedTest(ctx context.Context, request SpeedTestRequest) SpeedTestResponse {
	out := SpeedTestResponse{Provider: request.Provider, Protocol: request.Protocol}
	switch request.Protocol {
	case SpeedTestNNTP:
		if s.Usenet == nil {
			out.Error = "usenet not configured"
			return out
		}
		result := s.Usenet.SpeedTest(ctx, request.Provider, s.sample())
		out.Provider, out.SpeedMBps, out.LatencyMs = result.Provider, result.SpeedMBps, result.LatencyMs
		out.BytesRead, out.TestedAt, out.Error = result.BytesRead, result.TestedAt.Format(time.RFC3339), result.Error
	case SpeedTestDebrid:
		client, known := s.Clients()[request.Provider]
		if !known {
			out.Error = "debrid provider not found"
			return out
		}
		result := client.SpeedTest(ctx)
		if result.Error == "" {
			if link, found := s.Library.SampleLink(request.Provider); found {
				measureDownload(ctx, s.streamClient(), link, &result)
			}
			s.speedTests.Store(request.Provider, result)
		}
		out.Provider, out.SpeedMBps, out.LatencyMs = result.Provider, result.SpeedMBps, result.LatencyMs
		out.BytesRead, out.TestedAt, out.Error = result.BytesRead, result.TestedAt.Format(time.RFC3339), result.Error
	default:
		out.Error = "unknown protocol: " + request.Protocol
	}
	return out
}

func (s *Service) DebridSpeedTest(name string) (debridtypes.SpeedTestResult, bool) {
	return s.speedTests.Load(name)
}

func (s *Service) sample() usenet.Source {
	for _, entry := range s.Library.Entries() {
		if !entry.IsNZB() || entry.NZBMetaID == "" {
			continue
		}
		if files := entry.LiveFiles(); len(files) > 0 {
			return usenet.Source{MetaID: entry.NZBMetaID, FileID: files[0].ID, Files: entry.Files}
		}
	}
	return usenet.Source{}
}
