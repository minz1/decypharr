package migrate

import (
	"cmp"
	"slices"
)

type UnprovenPolicy string

const (
	UnprovenRefuse  UnprovenPolicy = ""
	UnprovenMigrate UnprovenPolicy = "migrate"
	UnprovenSkip    UnprovenPolicy = "skip"
)

const (
	stateCompleted    = "pausedUP"
	stateFailed       = "error"
	statusFailed      = "error"
	statusQueued      = "queued"
	statusDownloading = "downloading"
	statusDownloaded  = "downloaded"
)

type verdict struct {
	skip     string
	unproven bool
}

func proven(e *legacyEntry) bool { return e.isComplete || e.state == stateCompleted }

func failed(e *legacyEntry) bool { return e.state == stateFailed || e.status == statusFailed }

func arrived(p *legacyPlacement) bool { return p.status == statusDownloaded || p.hasDownloadedAt }

func attempt(e *legacyEntry) int64 { return cmp.Or(e.createdAt, e.addedOn) }

func judge(e *legacyEntry, grabs []*legacyEntry) verdict {
	downloaded := false
	for _, placement := range e.providers {
		downloaded = downloaded || arrived(placement)
	}
	switch {
	case failed(e):
		return verdict{skip: SkipFailed}
	case e.status == statusQueued && !downloaded:
		return verdict{skip: SkipQueued}
	case e.status == statusDownloading && !downloaded:
		return verdict{skip: SkipDownloading}
	case proven(e):
		return verdict{}
	}
	same := -1
	if stamp := attempt(e); stamp != 0 {
		same = slices.IndexFunc(grabs, func(grabbed *legacyEntry) bool { return attempt(grabbed) == stamp })
	}
	switch {
	case same >= 0 && proven(grabs[same]):
		return verdict{}
	case same >= 0 && failed(grabs[same]):
		return verdict{skip: SkipFailed}
	case same >= 0:
		return verdict{skip: SkipActive}
	case e.status == statusDownloaded && downloaded:
		return verdict{unproven: true}
	}
	return verdict{skip: SkipNotCompleted}
}

func grabReason(grabbed record) string {
	e := grabbed.entry
	switch {
	case grabbed.fault != nil:
		return SkipUndecodable
	case failed(e):
		return SkipFailed
	case proven(e):
		return SkipNeverFinished
	case e.status == statusQueued:
		return SkipQueued
	case e.status == statusDownloading:
		return SkipDownloading
	}
	return SkipActive
}
