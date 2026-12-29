package provider

import (
	"context"
	"math"
	"slices"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

type ReadingState uint8

const (
	StateUnknown ReadingState = iota
	StateQueued
	StateDownloading
	StateDownloaded
	StateRejected
	StateGone
	StateOther
)

type Reading struct {
	State          ReadingState
	Progress       float64
	Files          []File
	Reason         string
	NoAllowedFiles bool
	Incomplete     bool
}

type Lister func(context.Context) ListResult

func Fraction(done, whole float64) float64 {
	if whole <= 0 {
		return 0
	}
	fraction := done / whole
	switch {
	case math.IsNaN(fraction) || fraction < 0:
		return 0
	case fraction > 1:
		return 1
	}
	return fraction
}

func (b *Base) Observe(
	ctx context.Context,
	placement outcome.PlacementContext,
	read func(context.Context) (Reading, Fault),
	list Lister,
) PollResult {
	if !b.Owns(placement) {
		return PollResult{}
	}
	reading, fault := read(ctx)
	switch {
	case fault.Kind == FaultMissing:
		return b.absent(ctx, placement, list)
	case fault.Failed():
		return PollResult{Observation: fault.Observation(placement)}
	}
	return b.Report(placement, reading)
}

func (b *Base) absent(ctx context.Context, placement outcome.PlacementContext, list Lister) PollResult {
	if placement.AddedAt.IsZero() || b.fresh(placement) {
		return PollResult{Observation: outcome.NotYetVisible(placement, "not found within the settle window")}
	}
	listed := outcome.NotYetVisible(placement, "not found, but still listed")
	return PollResult{Observation: unlisted(placement, list(ctx), listed)}
}

func (b *Base) fresh(placement outcome.PlacementContext) bool {
	return !placement.AddedAt.IsZero() && b.config.Now().Sub(placement.AddedAt) < b.config.SettleWindow
}

func unlisted(placement outcome.PlacementContext, listing ListResult, listed outcome.Observation) outcome.Observation {
	switch {
	case listing.Failure.Kind() == outcome.ObsAccountError:
		return outcome.AccountError(placement, listing.Reason)
	case listing.Failure.Kind() != outcome.ObsInvalid:
		return outcome.TransientError(placement, "listing unreadable: "+listing.Reason)
	case listing.Holds(placement.ProviderTorrentID):
		return listed
	case !listing.Settled:
		return outcome.NotYetVisible(placement, "listing unproven: "+listing.Reason)
	}
	return outcome.ConfirmedAbsent(placement, "not in the settled, complete listing")
}

func (b *Base) Report(placement outcome.PlacementContext, reading Reading) PollResult {
	kept := slices.DeleteFunc(slices.Clone(reading.Files), func(f File) bool { return !b.Allows(f) })
	result := PollResult{NoAllowedFiles: reading.NoAllowedFiles}
	progress := Fraction(reading.Progress, 1)
	switch reading.State {
	case StateQueued:
		result.Observation = outcome.Queued(placement, progress)
		result.ProviderPhase = grab.ProviderQueued
	case StateDownloading, StateOther:
		result.Observation = outcome.Downloading(placement, progress)
		result.ProviderPhase = grab.ProviderDownloading
	case StateDownloaded:
		result.DownloadLinks = slices.DeleteFunc(slices.Clone(kept), func(f File) bool { return f.Link == "" })
		if reading.Incomplete || len(reading.Files) == 0 || len(result.DownloadLinks) != len(kept) {
			result.Observation = outcome.FinalizingNoLinks(placement)
			result.ProviderPhase = grab.ProviderFinalizing
			break
		}
		result.Observation = outcome.Ready(placement)
		result.ProviderPhase = grab.ProviderReady
		result.NoAllowedFiles = len(kept) == 0
	case StateRejected:
		return PollResult{Observation: outcome.ProviderRejected(placement, reading.Reason)}
	case StateGone:
		if placement.AddedAt.IsZero() || b.fresh(placement) {
			return PollResult{Observation: outcome.NotYetVisible(placement, reading.Reason)}
		}
		return PollResult{Observation: outcome.ConfirmedAbsent(placement, reading.Reason)}
	case StateUnknown:
		return PollResult{Observation: outcome.TransientError(placement, "the provider's state is unreadable")}
	}
	if len(reading.Files) == 0 {
		return result
	}
	files, err := EncodeFiles(kept)
	if err != nil {
		return PollResult{Observation: outcome.TransientError(placement, err.Error())}
	}
	result.FilesJSON = files
	return result
}
