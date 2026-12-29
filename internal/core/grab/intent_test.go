package grab_test

import (
	"encoding/json"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

func library() grab.PlacementKey {
	return grab.PlacementKey{Provider: provider, AccountID: account, ProviderTorrentID: torrent}
}

func TestIntentKeysAndBuckets(t *testing.T) {
	t.Parallel()
	ref := reference(t, torrent, 7)
	for name, tc := range map[string]struct {
		intent      grab.Intent
		key, bucket string
		target      grab.PlacementKey
	}{
		"arr fail": {
			grab.Intent{
				Kind: grab.IntentArrFail, GrabID: "g", FailureSeq: 3, Arr: "sonarr", Provider: provider, DownloadID: "h",
			},
			"arr_fail:g:3", "sonarr:realdebrid", grab.PlacementKey{},
		},
		"local arr fail": {
			grab.Intent{Kind: grab.IntentArrFail, GrabID: "g", FailureSeq: 1, Arr: "sonarr", DownloadID: "h"},
			"arr_fail:g:1", "sonarr:local", grab.PlacementKey{},
		},
		"provider delete": {
			grab.Intent{Kind: grab.IntentProviderDelete, GrabID: "g", Placement: ref},
			"provider_delete:g:7", "realdebrid:main", library(),
		},
		"library delete": {
			grab.DeleteLibraryPlacement("i", library(), why),
			`provider_delete:i:"realdebrid":"main":"ABC"`, "realdebrid:main", library(),
		},
		"directory": {
			grab.Intent{Kind: grab.IntentDirCleanup, GrabID: "g", DownloadDir: "/downloads/tv/g"},
			"dir_cleanup:g", "filesystem", grab.PlacementKey{},
		},
		"reacquire": {
			grab.ReacquireLibraryFile("sonarr", provider, "i", "f", why),
			"arr_reacquire:i:f", "sonarr:realdebrid", grab.PlacementKey{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := tc.intent.Validate(); err != nil {
				t.Error(err)
			}
			if key, bucket := tc.intent.DedupeKey(), tc.intent.TargetBucket(); key != tc.key || bucket != tc.bucket {
				t.Errorf("key %q bucket %q, want %q and %q", key, bucket, tc.key, tc.bucket)
			}
			if got := tc.intent.Target(); got != tc.target {
				t.Errorf("target = %+v, want %+v", got, tc.target)
			}
			text, err := json.Marshal(tc.intent)
			if err != nil {
				t.Fatal(err)
			}
			var got grab.Intent
			if err = json.Unmarshal(text, &got); err != nil || got != tc.intent {
				t.Errorf("%s became %+v, %v", text, got, err)
			}
		})
	}
}

func TestIntentValidateRefusesWhatCannotBeCarriedOut(t *testing.T) {
	t.Parallel()
	ref := reference(t, torrent, 7)
	missing := outcome.ArticlesMissing(answertest.Missing(t))
	for name, intent := range map[string]grab.Intent{
		"no kind":              {GrabID: "g"},
		"unknown kind":         {Kind: "arr_blocklist", GrabID: "g"},
		"fail, no grab":        {Kind: grab.IntentArrFail, FailureSeq: 1, Arr: "sonarr", DownloadID: "h"},
		"fail, no sequence":    {Kind: grab.IntentArrFail, GrabID: "g", Arr: "sonarr", DownloadID: "h"},
		"fail, no arr":         {Kind: grab.IntentArrFail, GrabID: "g", FailureSeq: 1, DownloadID: "h"},
		"fail, no download":    {Kind: grab.IntentArrFail, GrabID: "g", FailureSeq: 1, Arr: "sonarr"},
		"delete, no grab":      {Kind: grab.IntentProviderDelete, Placement: ref},
		"delete, no placement": {Kind: grab.IntentProviderDelete, GrabID: "g"},
		"delete of both": {
			Kind: grab.IntentProviderDelete, GrabID: "g", ItemID: "i", Placement: ref, LibraryPlacement: library(),
		},
		"library delete, zero id": grab.DeleteLibraryPlacement("i",
			grab.PlacementKey{Provider: provider, AccountID: account, ProviderTorrentID: "0"}, why),
		"library delete, no item": grab.DeleteLibraryPlacement("", library(), why),
		"directory, no path":      {Kind: grab.IntentDirCleanup, GrabID: "g"},
		"directory, no grab":      {Kind: grab.IntentDirCleanup, DownloadDir: "/downloads/tv/g"},
		"directory with a verdict": {
			Kind: grab.IntentDirCleanup, GrabID: "g", DownloadDir: "/downloads/tv/g", Verdict: missing,
		},
		"reacquire, no item": grab.ReacquireLibraryFile("sonarr", provider, "", "f", why),
		"reacquire, no file": grab.ReacquireLibraryFile("sonarr", provider, "i", "", why),
		"reacquire, no arr":  grab.ReacquireLibraryFile("", provider, "i", "f", why),
	} {
		if err := intent.Validate(); err == nil {
			t.Errorf("%s was accepted: %+v", name, intent)
		}
	}
	if key, bucket := (grab.Intent{}).DedupeKey(), (grab.Intent{}).TargetBucket(); key != "" || bucket != "" {
		t.Errorf("the zero intent has key %q and bucket %q", key, bucket)
	}
}

func TestParsePhase(t *testing.T) {
	t.Parallel()
	for _, phase := range grab.Phases() {
		if got, err := grab.ParsePhase(phase.String()); err != nil || got != phase {
			t.Errorf("ParsePhase(%q) = %v, %v", phase, got, err)
		}
	}
	for _, name := range []string{"", "invalid", "Queued", "phase(10)"} {
		if got, err := grab.ParsePhase(name); err == nil || got != grab.PhaseInvalid {
			t.Errorf("ParsePhase(%q) = %v, %v; want a refusal", name, got, err)
		}
	}
}

func TestLibraryIntentsReplaceUnreadableText(t *testing.T) {
	t.Parallel()
	for _, intent := range []grab.Intent{
		grab.DeleteLibraryPlacement("i", library(), "b\xffd"),
		grab.ReacquireLibraryFile("sonarr", provider, "i", "f", "b\xffd"),
	} {
		if intent.Reason != "b\uFFFDd" {
			t.Errorf("%s carries the reason %q", intent.Kind, intent.Reason)
		}
	}
}
