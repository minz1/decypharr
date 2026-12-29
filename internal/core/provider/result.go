package provider

import (
	"context"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

const notCached = "the release is not cached at the provider and uncached downloads are off"

func Named(providerTorrentID string) bool { return providerTorrentID != "" && providerTorrentID != "0" }

func (b *Base) Refused(fault Fault) SubmitResult {
	return SubmitResult{Observation: fault.Observation(b.Scope())}
}

func (b *Base) Unnamed() SubmitResult {
	return b.Refused(TransientFault("the provider accepted the add but named no torrent"))
}

func (b *Base) NotCached() SubmitResult {
	return b.Refused(Fault{Kind: FaultRejected, Reason: notCached})
}

func (b *Base) Abandon(placement outcome.PlacementContext, fault Fault) SubmitResult {
	return SubmitResult{Observation: fault.Observation(placement), Leftover: placement}
}

func (b *Base) Accept(placement outcome.PlacementContext, reading Reading) SubmitResult {
	switch reading.State {
	case StateQueued, StateDownloading, StateDownloaded, StateOther:
	case StateUnknown, StateRejected, StateGone:
		reading = Reading{State: StateQueued}
	}
	report := b.Report(placement, reading)
	return SubmitResult{
		Observation: report.Observation, Placement: placement, ProviderPhase: report.ProviderPhase,
		FilesJSON: report.FilesJSON, NoAllowedFiles: report.NoAllowedFiles,
	}
}

func (b *Base) Judge(request SubmitRequest, placement outcome.PlacementContext, reading Reading) SubmitResult {
	switch reading.State {
	case StateRejected:
		return b.Abandon(placement, Fault{Kind: FaultRejected, Reason: reading.Reason})
	case StateDownloaded:
		return b.Accept(placement, reading)
	case StateQueued, StateDownloading:
		if !request.DownloadUncached {
			return b.Abandon(placement, Fault{Kind: FaultRejected, Reason: notCached})
		}
	case StateUnknown, StateGone, StateOther:
		if !request.DownloadUncached {
			return b.Abandon(placement, TransientFault("the provider did not say whether the release is cached"))
		}
	}
	return b.Accept(placement, reading)
}

func (b *Base) Delete(
	ctx context.Context,
	placement outcome.PlacementContext,
	remove func(context.Context) Fault,
	list Lister,
) outcome.Observation {
	if !b.Owns(placement) {
		return outcome.Observation{}
	}
	fault := remove(ctx)
	switch fault.Kind {
	case FaultNone:
		return outcome.ConfirmedAbsent(placement, "the provider deleted the torrent")
	case FaultMissing:
		if b.fresh(placement) {
			return outcome.NotYetVisible(placement, "nothing to delete yet within the settle window")
		}
		listed := outcome.TransientError(placement, "the delete found nothing, but the torrent is still listed")
		return unlisted(placement, list(ctx), listed)
	case FaultRejected, FaultThrottled:
		fault.Kind = FaultTransient
	case FaultTransient, FaultAccount:
	}
	return fault.Observation(placement)
}

func (b *Base) Resolved(
	placement outcome.PlacementContext,
	link string,
	fault Fault,
) (string, outcome.Observation) {
	if !b.Owns(placement) {
		return "", outcome.Observation{}
	}
	if fault.Failed() {
		return "", fault.Observation(placement)
	}
	if link == "" {
		return "", outcome.TransientError(placement, "the provider returned no link")
	}
	return link, outcome.Ready(placement)
}

func ListFailure(scope outcome.PlacementContext, fault Fault) ListResult {
	if fault.Kind != FaultAccount {
		fault.Kind = FaultTransient
	}
	return ListResult{Failure: fault.Observation(scope), Reason: fault.Reason}
}
