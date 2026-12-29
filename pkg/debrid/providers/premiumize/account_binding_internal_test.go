package premiumize

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

const itemReply = `{"id":"item","name":"a.mkv","size":10,"link":"https://cdn.example/a.mkv"}`

func twoKeyProvider(t *testing.T, handler http.HandlerFunc) *Premiumize {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	pm, err := New(
		config.Debrid{Name: "premiumize", APIKey: "main", DownloadAPIKeys: []string{"second"}},
		nil,
		types.ProviderOptions{Logger: zerolog.Nop()},
	)
	if err != nil {
		t.Fatal(err)
	}
	pm.Host = server.URL
	return pm
}

func itemFile() *types.File {
	return &types.File{ID: "item", Name: "a.mkv", Link: linkScheme + "item"}
}

func TestADownloadLinkIsMadeByTheAccountItIsTaggedWith(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		secondSees bool
		want       string
	}{
		"selected account":        {secondSees: true, want: "second"},
		"item only in main cloud": {secondSees: false, want: "main"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var answered atomic.Value
			pm := twoKeyProvider(t, func(w http.ResponseWriter, r *http.Request) {
				key := r.Header.Get("Authorization")
				if key == "Bearer second" && !tc.secondSees {
					_, _ = fmt.Fprint(w, `{"status":"error","code":"not_found"}`)
					return
				}
				answered.Store(key)
				_, _ = fmt.Fprint(w, itemReply)
			})
			link, err := pm.GetDownloadLink(t.Context(), "id", itemFile())
			if err != nil || link.Token != tc.want || answered.Load() != "Bearer "+tc.want {
				t.Fatalf(
					"GetDownloadLink() = token %q made by %v, %v; want %s",
					link.Token,
					answered.Load(),
					err,
					tc.want,
				)
			}
		})
	}
}

func TestDeleteLinkForgetsALinkCachedUnderAnotherAccount(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	pm := twoKeyProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer second" {
			_, _ = fmt.Fprint(w, `{"status":"error","code":"not_found"}`)
			return
		}
		calls.Add(1)
		_, _ = fmt.Fprint(w, itemReply)
	})
	for range 2 {
		link, err := pm.GetDownloadLink(t.Context(), "id", itemFile())
		if err != nil {
			t.Fatal(err)
		}
		if err = pm.DeleteLink(t.Context(), link); err != nil {
			t.Fatalf("DeleteLink() error = %v", err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("item lookups = %d, a deleted link must be made again", calls.Load())
	}
}

func TestAListingForgetsTransfersItNoLongerHolds(t *testing.T) {
	t.Parallel()
	var listings atomic.Int32
	pm := twoKeyProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/folder/list":
			_, _ = fmt.Fprintf(w, `{"status":"success","content":[%s]}`,
				`{"id":"item","name":"a.mkv","type":"file","size":10,"link":"https://cdn.example/a.mkv"}`)
		case listings.Add(1) == 1:
			_, _ = fmt.Fprint(w, `{"status":"success","transfers":[`+
				`{"id":"a","name":"A","status":"finished","progress":1,"folder_id":"folder-a"}]}`)
		default:
			_, _ = fmt.Fprint(w, `{"status":"success","transfers":[]}`)
		}
	})
	pm.options.ValidateFile = nil
	for _, want := range []int{1, 0} {
		if _, err := pm.GetTorrents(t.Context()); err != nil {
			t.Fatal(err)
		}
		cached := 0
		pm.transferFiles.Range(func(_, _ any) bool { cached++; return true })
		if cached != want {
			t.Fatalf("cached file trees = %d, want %d", cached, want)
		}
	}
}
