package sabnzbd

import (
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

func TestProjectionCoversEveryPhase(t *testing.T) {
	t.Parallel()
	providers := []grab.ProviderPhase{
		grab.ProviderUnknown, grab.ProviderQueued, grab.ProviderDownloading, grab.ProviderFinalizing,
		grab.ProviderReady,
	}
	want := map[grab.Phase]slot{
		grab.PhaseQueued:        {status: "Queued", listed: true},
		grab.PhaseThrottled:     {status: "Queued", listed: true},
		grab.PhaseSubmitting:    {status: "Queued", listed: true},
		grab.PhaseProvider:      {status: "Downloading", progress: 0.25, listed: true},
		grab.PhaseAwaitingLinks: {status: "Downloading", progress: 1, listed: true},
		grab.PhaseActing:        {status: "Downloading", progress: 0.25, listed: true},
		grab.PhaseComplete:      {status: "Completed", progress: 1, history: true, listed: true},
		grab.PhaseFailed:        {status: "Failed", progress: 0.25, history: true, listed: true},
		grab.PhaseDeleting:      {},
		grab.PhaseInvalid:       {},
	}
	for _, phase := range grab.Phases() {
		expected, known := want[phase]
		if !known {
			t.Errorf("phase %s has no expectation", phase)
			continue
		}
		for _, provider := range providers {
			if phase == grab.PhaseProvider && provider == grab.ProviderQueued {
				expected.status = "Queued"
			} else if phase == grab.PhaseProvider {
				expected.status = "Downloading"
			}
			if got := project(phase, provider, 0.25); got != expected {
				t.Errorf("%s/%q: %+v, want %+v", phase, provider, got, expected)
			}
		}
	}
	if got := project(grab.PhaseInvalid, grab.ProviderUnknown, 1); got.listed {
		t.Errorf("an invalid phase is listed: %+v", got)
	}
}

func binderyBlocks(message string) bool {
	lower := strings.ToLower(message)
	for _, prefix := range []string{
		"aborted, cannot be completed", "download failed - not on your server(s)", "download might fail, only",
		"repair failed, not enough repair blocks", "repairing failed, repair failed.", "unpacking failed, crc error",
		"unpacking failed, unable to find", "unpacking failed, archive requires a password", "corrupt rar file",
		"unusable rar file", "rar files failed to verify", "some files failed to verify against",
		"aborted, encryption detected", "aborted, unwanted extension detected",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func TestOnlyMissingArticlesCarriesTheBlocklistPrefix(t *testing.T) {
	t.Parallel()
	missing := outcome.ArticlesMissing(answertest.Missing(t))
	got := newMessages().failure(
		grab.State{Phase: grab.PhaseFailed, FailureVerdict: missing, FailureReason: "430 on every server"},
	)
	if got != "Download failed - Not on your server(s) - 430 on every server" {
		t.Errorf("missing articles: %q", got)
	}
}

func TestOtherVerdictsNeverAskForABlocklist(t *testing.T) {
	t.Parallel()
	rejected := outcome.VerdictOnRelease(
		outcome.ProviderRejected(outcome.PlacementContext{Provider: "realdebrid"}, "infringing file"))
	if rejected.Kind() != outcome.VerdictProviderRejected {
		t.Fatalf("verdict kind %v", rejected.Kind())
	}
	reasons := []string{
		"missing articles: 430 No Such Article",
		"Download failed - Not on your server(s) - 430",
		" - DOWNLOAD FAILED - NOT ON YOUR SERVER(S) - x",
		"Aborted, cannot be completed - x",
		"Unusable RAR file - Corrupt RAR file - x",
		"Corrupt Corrupt RAR fileRAR file",
		"Not on your server(s)",
		"Unpacking failed, archive requires a password - x",
		"Aborted, unwanted extension detected",
	}
	for _, verdict := range []outcome.ReleaseVerdict{{}, rejected} {
		for _, reason := range reasons {
			got := newMessages().failure(grab.State{Phase: grab.PhaseFailed, FailureVerdict: verdict, FailureReason: reason})
			if binderyBlocks(got) || got == "" || strings.Contains(strings.ToLower(got), "not on your server") {
				t.Errorf("%v %q became %q", verdict.Kind(), reason, got)
			}
		}
	}
	plain := grab.State{Phase: grab.PhaseFailed, FailureVerdict: rejected, FailureReason: "infringing file"}
	if got := newMessages().failure(plain); got != "infringing file" {
		t.Errorf("a plain reason became %q", got)
	}
	plain.Phase = grab.PhaseComplete
	if got := newMessages().failure(plain); got != "" {
		t.Errorf("a completed grab says %q", got)
	}
}

func TestSizesAndNames(t *testing.T) {
	t.Parallel()
	for size, want := range map[int64]string{
		0: "0 B", 1023: "1023 B", 1024: "1.00 K", 3 << 20: "3.00 M", 5 << 30: "5.00 G", 1 << 40: "1.00 T",
	} {
		if got := humanSize(size); got != want {
			t.Errorf("%d: %q, want %q", size, got, want)
		}
	}
	for filename, want := range map[string][2]string{
		"Show.nzb":          {"Show", ""},
		`C:\dir\Show.NZB`:   {"Show", ""},
		"Show {{p w&}}.nzb": {"Show", "p w&"},
		"{{only}}.nzb":      {"{{only}}", ""},
		"Show {{open.nzb":   {"Show {{open", ""},
		"Show.S01.mkv":      {"Show.S01.mkv", ""},
	} {
		if name, password := releaseName(filename); name != want[0] || password != want[1] {
			t.Errorf("%q: %q %q", filename, name, password)
		}
	}
}

func TestInspectRefusesWhatIsPlainlyNoNZB(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"empty": "", "html": "<html></html>", "text": "not xml <", "no segments": "<nzb></nzb>",
	} {
		if _, err := inspect([]byte(content)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	latin := "<?xml version=\"1.0\" encoding=\"iso-8859-1\"?><nzb><file subject=\"caf\xe9\">" +
		`<segments><segment bytes="3">a</segment><segment bytes="-9">b</segment></segments></file></nzb>`
	if size, err := inspect([]byte(latin)); err != nil || size != 3 {
		t.Errorf("latin-1: %d, %v", size, err)
	}
	cut := `<nzb><file><segments><segment bytes="5">a</segment><broken`
	if size, err := inspect([]byte(cut)); err != nil || size != 5 {
		t.Errorf("a damaged tail is for the usenet parser to judge: %d, %v", size, err)
	}
}
