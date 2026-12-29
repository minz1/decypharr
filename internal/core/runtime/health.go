package runtime

import (
	"context"
	"errors"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/nntp"
)

type Health uint8

const (
	HealthUnknown Health = iota
	HealthGood
	HealthBroken
	HealthMissing
)

type FileHealth struct {
	fileID string
	health Health
	reason string
}

func (f FileHealth) FileID() string { return f.fileID }

func (f FileHealth) Health() Health { return f.health }

func (f FileHealth) Reason() string { return f.reason }

func Healthy(fileID string) FileHealth { return FileHealth{fileID: fileID, health: HealthGood} }

func Unsure(fileID, reason string) FileHealth { return FileHealth{fileID: fileID, reason: reason} }

func Missing(fileID, reason string) FileHealth {
	return FileHealth{fileID: fileID, health: HealthMissing, reason: reason}
}

func Lost(fileID string, seen outcome.Observation) FileHealth {
	out := Unsure(fileID, seen.String()+": "+seen.Reason())
	if seen.Kind() == outcome.ObsConfirmedAbsent || seen.Kind() == outcome.ObsProviderRejected {
		out.health = HealthBroken
	}
	return out
}

func Dead(fileID string, verdict outcome.ReleaseVerdict) FileHealth {
	out := Unsure(fileID, verdict.String())
	if verdict.Kind() == outcome.VerdictArticlesMissing {
		out.health = HealthBroken
	}
	return out
}

type Prober interface {
	Probe(ctx context.Context, item store.LibraryItemSnapshot) []FileHealth
}

const defaultSegmentSamples = 5

type ProberConfig struct {
	Providers      []provider.Client
	Manifests      *meta.Store
	Articles       usenet.Articles
	SegmentSamples int
}

type StandardProber struct {
	config ProberConfig
}

func NewProber(config ProberConfig) (*StandardProber, error) {
	if (config.Manifests == nil) != (config.Articles == nil) {
		return nil, errors.New("library prober: the manifest store and the article source go together")
	}
	if config.SegmentSamples < 0 {
		return nil, errors.New("library prober: the segment samples are negative")
	}
	if config.SegmentSamples == 0 {
		config.SegmentSamples = defaultSegmentSamples
	}
	return &StandardProber{config: config}, nil
}

func (p *StandardProber) Probe(ctx context.Context, item store.LibraryItemSnapshot) []FileHealth {
	if item.Protocol == grab.ProtocolNZB {
		return p.probeArticles(ctx, item)
	}
	return p.probePlacement(ctx, item)
}

func every(item store.LibraryItemSnapshot, judge func(fileID string) FileHealth) []FileHealth {
	var out []FileHealth
	for _, file := range item.Files {
		if !file.Deleted {
			out = append(out, judge(file.ID))
		}
	}
	return out
}

func (p *StandardProber) probePlacement(ctx context.Context, item store.LibraryItemSnapshot) []FileHealth {
	for _, client := range p.config.Providers {
		if bucketOf(client) != item.Active.Bucket() {
			continue
		}
		polled := client.Poll(ctx, activeContext(item))
		if seen := polled.Observation; seen.Kind() != outcome.ObsReady {
			return every(item, func(fileID string) FileHealth { return Lost(fileID, seen) })
		}
		absent, err := lacking(polled.FilesJSON, item.Files)
		return every(item, func(fileID string) FileHealth {
			switch {
			case err != nil:
				return Unsure(fileID, "the provider listed no readable files")
			case absent[fileID]:
				return Missing(fileID, "the provider has the torrent, but not this file")
			}
			return Healthy(fileID)
		})
	}
	return every(item, func(fileID string) FileHealth { return Unsure(fileID, "no client for its provider") })
}

func activeContext(item store.LibraryItemSnapshot) outcome.PlacementContext {
	var held store.LibraryPlacement
	for _, placement := range item.Placements {
		if placement.Key == item.Active {
			held = placement.LibraryPlacement
		}
	}
	return placedAt(item.Active, held.DownloadedAt, item.CreatedAt)
}

func placedAt(key grab.PlacementKey, downloadedAt, createdAt time.Time) outcome.PlacementContext {
	added := downloadedAt
	if added.IsZero() {
		added = createdAt
	}
	return outcome.PlacementContext{
		Provider: key.Provider, AccountID: key.AccountID, ProviderTorrentID: key.ProviderTorrentID, AddedAt: added,
	}
}

func (p *StandardProber) probeArticles(ctx context.Context, item store.LibraryItemSnapshot) []FileHealth {
	unsure := func(reason string) []FileHealth {
		return every(item, func(fileID string) FileHealth { return Unsure(fileID, reason) })
	}
	if p.config.Manifests == nil {
		return unsure("usenet is not configured")
	}
	manifest, err := p.config.Manifests.Read(item.NZBMetaID)
	if err != nil {
		return unsure("the manifest is unreadable")
	}
	segments := map[string][]meta.Segment{}
	for _, file := range manifest.Files {
		segments[file.Name] = file.Segments
	}
	var out []FileHealth
	for _, file := range item.Files {
		if !file.Deleted {
			out = append(out, p.probeFile(ctx, file.ID, segments[file.Name]))
		}
	}
	return out
}

func (p *StandardProber) probeFile(ctx context.Context, fileID string, segments []meta.Segment) FileHealth {
	if len(segments) == 0 {
		return Unsure(fileID, "the manifest names no articles for it")
	}
	unproven := false
	for _, at := range sampled(len(segments), p.config.SegmentSamples) {
		answer, _ := p.config.Articles.Stat(ctx, segments[at].MessageID)
		if verdict := outcome.ArticlesMissing(answer); verdict.Kind() == outcome.VerdictArticlesMissing {
			return Dead(fileID, verdict)
		}
		unproven = unproven || answer.Kind() != nntp.AnswerFound
	}
	if unproven {
		return Unsure(fileID, "an article could not be checked")
	}
	return Healthy(fileID)
}

func sampled(count, samples int) []int {
	if samples >= count {
		samples = count
	}
	out := make([]int, 0, samples)
	for i := range samples {
		at := 0
		if samples > 1 {
			at = i * (count - 1) / (samples - 1)
		}
		out = append(out, at)
	}
	return out
}
