package grab

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

type Protocol string

const (
	ProtocolTorrent Protocol = "torrent"
	ProtocolNZB     Protocol = "nzb"
)

func (p Protocol) Valid() bool { return p == ProtocolTorrent || p == ProtocolNZB }

type ProviderPhase string

const (
	ProviderUnknown     ProviderPhase = ""
	ProviderQueued      ProviderPhase = "queued"
	ProviderDownloading ProviderPhase = "downloading"
	ProviderFinalizing  ProviderPhase = "finalizing"
	ProviderReady       ProviderPhase = "ready"
)

func (p ProviderPhase) Valid() bool {
	switch p {
	case ProviderUnknown, ProviderQueued, ProviderDownloading, ProviderFinalizing, ProviderReady:
		return true
	}
	return false
}

type Admission = profile.Admission

type State struct {
	ID             string
	LookupKey      string
	Protocol       Protocol
	ReleaseName    string
	Admission      Admission
	Phase          Phase
	PhaseSince     time.Time
	ProviderPhase  ProviderPhase
	Progress       float64
	StalledSince   time.Time
	DownloadedAt   time.Time
	LinksReadyAt   time.Time
	ThrottleCount  int
	FailureSeq     int
	FailureReason  string
	FailureVerdict outcome.ReleaseVerdict
	FailureAt      time.Time
	Active         PlacementRef
	NZBMetaID      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type NewParams struct {
	ID          string
	LookupKey   string
	Protocol    Protocol
	ReleaseName string
	Admission   Admission
	At          time.Time
}

func New(params NewParams) (State, error) {
	var problems []error
	require := func(ok bool, problem string) {
		if !ok {
			problems = append(problems, errors.New(problem))
		}
	}
	at, dated := instant(params.At)
	require(params.ID != "" && readable(params.ID) == params.ID, "no readable id")
	require(params.LookupKey != "" && readable(params.LookupKey) == params.LookupKey, "no readable lookup key")
	require(params.Protocol.Valid(), fmt.Sprintf("protocol %q is not torrent or nzb", params.Protocol))
	require(params.ReleaseName != "", "no release name")
	require(dated, "no admission time")
	problems = append(problems, params.Admission.Validate(params.ID))
	if err := errors.Join(problems...); err != nil {
		return State{}, fmt.Errorf("admit grab %q: %w", params.ID, err)
	}
	key := params.LookupKey
	if params.Protocol == ProtocolTorrent {
		key = strings.ToLower(key)
	}
	return State{
		ID: params.ID, LookupKey: key, Protocol: params.Protocol, ReleaseName: readable(params.ReleaseName),
		Admission: params.Admission, Phase: PhaseQueued, PhaseSince: at, CreatedAt: at, UpdatedAt: at,
	}, nil
}

func instant(t time.Time) (time.Time, bool) {
	if t.Unix() <= 0 || t.After(time.Unix(0, math.MaxInt64)) {
		return time.Time{}, false
	}
	return time.Unix(0, t.UnixNano()).UTC(), true
}

func (st State) enter(phase Phase, at time.Time) State {
	st.Phase, st.PhaseSince, st.StalledSince = phase, at, time.Time{}
	return st
}

func (st State) stall(at time.Time) State {
	if st.StalledSince.IsZero() {
		st.StalledSince = at
	}
	return st
}

func (st State) hold(placement PlacementRef, phase ProviderPhase) State {
	st.Active, st.ProviderPhase = placement, phase
	st.Progress, st.StalledSince, st.DownloadedAt, st.LinksReadyAt = 0, time.Time{}, time.Time{}, time.Time{}
	return st
}

func (st State) letGo() State { return st.hold(PlacementRef{}, ProviderUnknown) }

func readable(text string) string { return strings.ToValidUTF8(text, "\uFFFD") }
