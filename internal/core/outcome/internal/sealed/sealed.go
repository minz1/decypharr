package sealed

import (
	"fmt"
	"time"
)

type ObservationKind uint8

const (
	ObsInvalid ObservationKind = iota
	ObsQueued
	ObsDownloading
	ObsFinalizingNoLinks
	ObsReady
	ObsNotYetVisible
	ObsConfirmedAbsent
	ObsProviderRejected
	ObsThrottled
	ObsTransientError
	ObsAccountError
)

func (k ObservationKind) String() string {
	switch k {
	case ObsInvalid:
		return "invalid"
	case ObsQueued:
		return "queued"
	case ObsDownloading:
		return "downloading"
	case ObsFinalizingNoLinks:
		return "finalizing_no_links"
	case ObsReady:
		return "ready"
	case ObsNotYetVisible:
		return "not_yet_visible"
	case ObsConfirmedAbsent:
		return "confirmed_absent"
	case ObsProviderRejected:
		return "provider_rejected"
	case ObsThrottled:
		return "throttled"
	case ObsTransientError:
		return "transient_error"
	case ObsAccountError:
		return "account_error"
	}
	return "unknown"
}

type PlacementContext struct {
	Provider          string
	AccountID         string
	ProviderTorrentID string
	AddedAt           time.Time
}

func (p PlacementContext) Named() bool {
	return p.Provider != "" && p.AccountID != "" && p.ProviderTorrentID != "" && p.ProviderTorrentID != "0"
}

type Observation struct {
	kind      ObservationKind
	placement PlacementContext
	progress  float64
	reason    string
}

func NewProgress(kind ObservationKind, placement PlacementContext, progress float64) Observation {
	if placement.Named() && progress >= 0 && progress <= 1 {
		return Observation{kind: kind, placement: placement, progress: progress}
	}
	return Observation{}
}

func NewPlaced(kind ObservationKind, placement PlacementContext, reason string) Observation {
	if placement.Named() {
		return Observation{kind: kind, placement: placement, reason: reason}
	}
	return Observation{}
}

func NewRefusal(kind ObservationKind, placement PlacementContext, reason string) Observation {
	if placement.Provider != "" {
		return Observation{kind: kind, placement: placement, reason: reason}
	}
	return Observation{}
}

func (o Observation) Kind() ObservationKind { return o.kind }

func (o Observation) Placement() PlacementContext { return o.placement }

func (o Observation) Progress() float64 { return o.progress }

func (o Observation) Reason() string { return o.reason }

func (o Observation) String() string { return o.kind.String() }

type VerdictKind uint8

const (
	VerdictNone VerdictKind = iota
	VerdictArticlesMissing
	VerdictProviderRejected
)

func (k VerdictKind) String() string {
	switch k {
	case VerdictNone:
		return "none"
	case VerdictArticlesMissing:
		return "articles_missing"
	case VerdictProviderRejected:
		return "provider_rejected"
	}
	return "unknown"
}

type ReleaseVerdict struct {
	kind VerdictKind
}

func NewVerdict(kind VerdictKind) ReleaseVerdict { return ReleaseVerdict{kind: kind} }

func (v ReleaseVerdict) Kind() VerdictKind { return v.kind }

func (v ReleaseVerdict) String() string { return v.kind.String() }

func (v ReleaseVerdict) MarshalText() ([]byte, error) {
	switch v.kind {
	case VerdictNone:
		return []byte{}, nil
	case VerdictArticlesMissing, VerdictProviderRejected:
		return []byte(v.kind.String()), nil
	}
	return nil, fmt.Errorf("unknown release verdict %d", v.kind)
}

func (v *ReleaseVerdict) UnmarshalText(text []byte) error {
	for _, kind := range []VerdictKind{VerdictNone, VerdictArticlesMissing, VerdictProviderRejected} {
		known := ReleaseVerdict{kind: kind}
		if name, err := known.MarshalText(); err == nil && string(name) == string(text) {
			*v = known
			return nil
		}
	}
	return fmt.Errorf("unknown release verdict %q", text)
}
