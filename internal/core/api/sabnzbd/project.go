package sabnzbd

import (
	"regexp"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

const (
	statusQueued      = "Queued"
	statusDownloading = "Downloading"
	statusCompleted   = "Completed"
	statusFailed      = "Failed"

	missingArticlesPrefix = "Download failed - Not on your server(s) - "
	unexplainedFailure    = "the download failed"
)

type messages struct {
	contentFailures *regexp.Regexp
}

func newMessages() messages {
	return messages{contentFailures: regexp.MustCompile(`(?i)` + strings.Join([]string{
		`aborted, cannot be completed`,
		`download failed - not on your server\(s\)`,
		`not on your server\(s\)`,
		`download might fail, only`,
		`repair failed, not enough repair blocks`,
		`repairing failed, repair failed\.`,
		`unpacking failed, crc error`,
		`unpacking failed, unable to find`,
		`unpacking failed, archive requires a password`,
		`corrupt rar file`,
		`unusable rar file`,
		`rar files failed to verify`,
		`some files failed to verify against`,
		`aborted, encryption detected`,
		`aborted, unwanted extension detected`,
	}, "|"))}
}

type slot struct {
	status   string
	progress float64
	history  bool
	listed   bool
}

func project(phase grab.Phase, provider grab.ProviderPhase, progress float64) slot {
	view := slot{progress: api.Progress(phase, progress), listed: true}
	switch phase {
	case grab.PhaseQueued, grab.PhaseThrottled, grab.PhaseSubmitting:
		view.status = statusQueued
	case grab.PhaseProvider:
		view.status = providerStatus(provider)
	case grab.PhaseAwaitingLinks, grab.PhaseActing:
		view.status = statusDownloading
	case grab.PhaseComplete:
		view.status, view.history = statusCompleted, true
	case grab.PhaseFailed:
		view.status, view.history = statusFailed, true
	case grab.PhaseDeleting, grab.PhaseInvalid:
		return slot{}
	}
	return view
}

func providerStatus(provider grab.ProviderPhase) string {
	switch provider {
	case grab.ProviderQueued:
		return statusQueued
	case grab.ProviderUnknown, grab.ProviderDownloading, grab.ProviderFinalizing, grab.ProviderReady:
		return statusDownloading
	}
	return statusDownloading
}

func (m messages) failure(st grab.State) string {
	if st.Phase != grab.PhaseFailed {
		return ""
	}
	if st.FailureVerdict.Kind() == outcome.VerdictArticlesMissing {
		return missingArticlesPrefix + st.FailureReason
	}
	return m.neutralized(st.FailureReason)
}

func (m messages) neutralized(reason string) string {
	for {
		next := m.contentFailures.ReplaceAllString(reason, "")
		if next == reason {
			break
		}
		reason = next
	}
	if reason = strings.TrimLeft(reason, " \t\r\n-:.,"); reason == "" {
		return unexplainedFailure
	}
	return reason
}
