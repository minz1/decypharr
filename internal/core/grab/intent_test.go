package grab_test

import (
	"encoding/json"
	"testing"
	"time"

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
			grab.DeleteLibraryPlacement("i", "scan-1", library(), why),
			"provider_delete:i:scan-1:realdebrid:main:ABC", "realdebrid:main", library(),
		},
		"orphan delete": {
			grab.DeleteOrphanPlacement("g", library(), why),
			"provider_delete:orphan:g:realdebrid:main:ABC", "realdebrid:main", library(),
		},
		"unresolved add of a grab": {
			grab.ReconcileAdd(grab.AddOwner{GrabID: "g"}, library(), "ABCDEF", "try-1", time.Unix(1, 0)),
			"provider_delete:add:g::try-1:realdebrid:main:abcdef", "realdebrid:main",
			grab.PlacementKey{Provider: provider, AccountID: account},
		},
		"unresolved add of an item": {
			grab.ReconcileAdd(grab.AddOwner{ItemID: "i"}, library(), "abcdef", "try-1", time.Unix(1, 0)),
			"provider_delete:add::i:try-1:realdebrid:main:abcdef", "realdebrid:main",
			grab.PlacementKey{Provider: provider, AccountID: account},
		},
		"directory": {
			grab.Intent{Kind: grab.IntentDirCleanup, GrabID: "g", DownloadDir: "/downloads/tv/g"},
			"dir_cleanup:g", "filesystem", grab.PlacementKey{},
		},
		"reacquire": {
			grab.ReacquireLibraryFile("sonarr", provider, "i", "f", "repair-1", why),
			"arr_reacquire:i:f:repair-1", "sonarr:realdebrid", grab.PlacementKey{},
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
			if err = json.Unmarshal(text, &got); err == nil {
				t.Errorf("%s was decoded outside the store as %+v", text, got)
			}
		})
	}
}

func TestIntentValidateRefusesWhatCannotBeCarriedOut(t *testing.T) {
	t.Parallel()
	ref := reference(t, torrent, 7)
	missing := outcome.ArticlesMissing(answertest.Missing(t))
	edited := func(intent grab.Intent, edit func(*grab.Intent)) grab.Intent {
		edit(&intent)
		return intent
	}
	add := grab.ReconcileAdd(grab.AddOwner{GrabID: "g"}, library(), "hash", "try-1", time.Unix(1, 0))
	reacquire := grab.ReacquireLibraryFile("sonarr", provider, "i", "f", "repair-1", why)
	retire := grab.DeleteLibraryPlacement("i", "scan-1", library(), why)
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
		"library delete, zero id": grab.DeleteLibraryPlacement("i", "scan-1",
			grab.PlacementKey{Provider: provider, AccountID: account, ProviderTorrentID: "0"}, why),
		"library delete, no item":       grab.DeleteLibraryPlacement("", "scan-1", library(), why),
		"library delete, no occurrence": grab.DeleteLibraryPlacement("i", "", library(), why),
		"library delete of a grab": {
			Kind: grab.IntentProviderDelete, GrabID: "g", ItemID: "i", Occurrence: "scan-1", LibraryPlacement: library(),
		},
		"orphan delete, no grab":    grab.DeleteOrphanPlacement("", library(), why),
		"orphan delete, no torrent": grab.DeleteOrphanPlacement("g", grab.PlacementKey{Provider: provider}, why),
		"orphan delete, repeated": {
			Kind: grab.IntentProviderDelete, GrabID: "g", Occurrence: "scan-1", LibraryPlacement: library(),
		},
		"grab delete, repeated":  {Kind: grab.IntentProviderDelete, GrabID: "g", Occurrence: "scan-1", Placement: ref},
		"grab delete of an item": {Kind: grab.IntentProviderDelete, GrabID: "g", ItemID: "i", Placement: ref},
		"directory, repeated": {
			Kind: grab.IntentDirCleanup, GrabID: "g", Occurrence: "scan-1", DownloadDir: "/downloads/tv/g",
		},
		"fail, repeated": {
			Kind: grab.IntentArrFail, GrabID: "g", Occurrence: "scan-1", FailureSeq: 1, Arr: "sonarr", DownloadID: "h",
		},
		"directory, no path": {Kind: grab.IntentDirCleanup, GrabID: "g"},
		"directory, no grab": {Kind: grab.IntentDirCleanup, DownloadDir: "/downloads/tv/g"},
		"directory with a verdict": {
			Kind: grab.IntentDirCleanup, GrabID: "g", DownloadDir: "/downloads/tv/g", Verdict: missing,
		},
		"add, no owner":            edited(add, func(i *grab.Intent) { i.GrabID = "" }),
		"add, two owners":          edited(add, func(i *grab.Intent) { i.ItemID = "i" }),
		"add, no attempt":          edited(add, func(i *grab.Intent) { i.Occurrence = "" }),
		"add, no account":          edited(add, func(i *grab.Intent) { i.LibraryPlacement.AccountID = "" }),
		"add, no start":            edited(add, func(i *grab.Intent) { i.PlacementAddedAt = time.Time{} }),
		"add of a known torrent":   edited(add, func(i *grab.Intent) { i.LibraryPlacement = library() }),
		"provisional add":          edited(add, func(i *grab.Intent) { i.Provisional = true }),
		"provisional reacquire":    edited(reacquire, func(i *grab.Intent) { i.Provisional = true }),
		"provisional orphan":       edited(grab.DeleteOrphanPlacement("g", library(), why), func(i *grab.Intent) { i.Provisional = true }),
		"recovered delete":         edited(retire, func(i *grab.Intent) { i.Recovered = true }),
		"delete with a manifest":   edited(retire, func(i *grab.Intent) { i.NZBMetaID = "meta" }),
		"reacquire, no item":       grab.ReacquireLibraryFile("sonarr", provider, "", "f", "repair-1", why),
		"reacquire, no file":       grab.ReacquireLibraryFile("sonarr", provider, "i", "", "repair-1", why),
		"reacquire, no arr":        grab.ReacquireLibraryFile("", provider, "i", "f", "repair-1", why),
		"reacquire, no occurrence": grab.ReacquireLibraryFile("sonarr", provider, "i", "f", "", why),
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
		grab.DeleteLibraryPlacement("i", "scan-1", library(), "b\xffd"),
		grab.DeleteOrphanPlacement("g", library(), "b\xffd"),
		grab.ReacquireLibraryFile("sonarr", provider, "i", "f", "repair-1", "b\xffd"),
	} {
		if intent.Reason != "b\uFFFDd" {
			t.Errorf("%s carries the reason %q", intent.Kind, intent.Reason)
		}
	}
}

func TestDifferentIntentsNeverShareAKey(t *testing.T) {
	t.Parallel()
	placement := func(provider, account string) grab.PlacementKey {
		return grab.PlacementKey{Provider: provider, AccountID: account, ProviderTorrentID: torrent}
	}
	seen := map[string]grab.Intent{}
	for _, intent := range []grab.Intent{
		grab.DeleteOrphanPlacement("g", library(), why),
		grab.DeleteLibraryPlacement("orphan", "g", library(), why),
		grab.DeleteLibraryPlacement("i", "g", library(), why),
		grab.DeleteLibraryPlacement("add", "g", library(), why),
		grab.ReconcileAdd(grab.AddOwner{GrabID: "g"}, library(), "hash", "1", time.Unix(1, 0)),
		grab.ReconcileAdd(grab.AddOwner{ItemID: "g"}, library(), "hash", "1", time.Unix(1, 0)),
		grab.ReconcileAdd(grab.AddOwner{GrabID: "g"}, library(), "hash", "2", time.Unix(1, 0)),
		grab.ReconcileAdd(grab.AddOwner{GrabID: "g"}, library(), "other", "1", time.Unix(1, 0)),
		grab.DeleteLibraryPlacement("i", "g:realdebrid", placement("x", "y"), why),
		grab.DeleteLibraryPlacement("i:g", "realdebrid", placement("x", "y"), why),
		grab.DeleteLibraryPlacement("i", "a", placement("b:c", "d"), why),
		grab.DeleteLibraryPlacement("i", "a", placement("b", "c:d"), why),
		grab.DeleteLibraryPlacement("i", "a:b", placement("c", "d"), why),
		grab.DeleteLibraryPlacement("i", `"a:b"`, placement("c", "d"), why),
		grab.ReacquireLibraryFile("sonarr", provider, "i", "f:1", "2", why),
		grab.ReacquireLibraryFile("sonarr", provider, "i", "f", "1:2", why),
	} {
		key := intent.DedupeKey()
		if other, taken := seen[key]; taken {
			t.Errorf("%+v and %+v share the key %q", intent, other, key)
		}
		seen[key] = intent
	}
}
