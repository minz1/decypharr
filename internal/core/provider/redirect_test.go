package provider_test

import (
	"net/http"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
	"github.com/sirrobot01/decypharr/internal/core/provider/realdebrid"
	"github.com/sirrobot01/decypharr/internal/core/provider/torbox"
	"github.com/sirrobot01/decypharr/internal/request"
)

type following struct{ *http.Client }

func TestARedirectedAddNeverReachesItsTarget(t *testing.T) {
	t.Parallel()
	doers := map[string]func() provider.Doer{
		"the standard client": func() provider.Doer { return &http.Client{} },
		"a following doer":    func() provider.Doer { return following{&http.Client{}} },
		"the shared client": func() provider.Doer {
			return request.New(zerolog.Nop(), nil, request.WithMaxRetries(0))
		},
	}
	adds := map[string]struct {
		route  string
		build  func(provider.Config) (provider.Client, error)
		upload []byte
	}{
		"addMagnet":            {"POST /torrents/addMagnet", newRealDebrid, nil},
		"addTorrent":           {"PUT /torrents/addTorrent", newRealDebrid, []byte("d4:infoe")},
		"createtorrent":        {"POST /api/torrents/createtorrent", newTorBox, nil},
		"createtorrent upload": {"POST /api/torrents/createtorrent", newTorBox, []byte("d4:infoe")},
	}
	for doer, build := range doers {
		for name, add := range adds {
			for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
				t.Run(doer+" "+name+" "+http.StatusText(status), func(t *testing.T) {
					t.Parallel()
					reply := providertest.Redirect("/elsewhere")
					reply.Status = status
					wire := providertest.Serve(t, providertest.Routes{add.route: {reply}})
					config := wire.Config()
					config.HTTP = build()
					client := providertest.Client(t, add.build, config)
					submit := providertest.Request()
					submit.TorrentBytes = add.upload
					got := client.Submit(t.Context(), submit)
					providertest.Kind(t, got.Observation, outcome.ObsTransientError)
					if got.Accepted() || got.Leftover.Named() || wire.Total() != 1 {
						t.Fatalf("result = %+v after %d requests", got, wire.Total())
					}
				})
			}
		}
	}
}

func TestTheCallersClientKeepsItsRedirectPolicy(t *testing.T) {
	t.Parallel()
	shared := &http.Client{}
	config := providertest.Serve(t, nil).Config()
	config.HTTP = shared
	providertest.Client(t, newRealDebrid, config)
	if shared.CheckRedirect != nil {
		t.Fatal("the caller's client was changed")
	}
}

func TestARedirectedDeleteNeverReachesItsTarget(t *testing.T) {
	t.Parallel()
	doers := map[string]func() provider.Doer{
		"the standard client": func() provider.Doer { return &http.Client{} },
		"the shared client": func() provider.Doer {
			return request.New(zerolog.Nop(), nil, request.WithMaxRetries(0))
		},
	}
	for name, build := range doers {
		for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			t.Run(name+" "+http.StatusText(status), func(t *testing.T) {
				t.Parallel()
				reply := providertest.Redirect("/torrents/delete/OTHER")
				reply.Status = status
				wire := providertest.Serve(t, providertest.Routes{
					"DELETE /torrents/delete/AB1":   {reply},
					"DELETE /torrents/delete/OTHER": {providertest.Status(http.StatusNoContent, "")},
				})
				config := wire.Config()
				config.HTTP = build()
				client := providertest.Client(t, newRealDebrid, config)
				placement := outcome.PlacementContext{
					Provider:          "realdebrid",
					AccountID:         providertest.AccountID,
					ProviderTorrentID: "AB1",
				}
				got := client.DeleteTorrent(t.Context(), placement)
				providertest.Kind(t, got, outcome.ObsTransientError)
				if wire.Total() != 1 {
					t.Fatalf("total requests = %d, want 1", wire.Total())
				}
			})
		}
	}
}

func newRealDebrid(config provider.Config) (provider.Client, error) { return realdebrid.New(config) }

func newTorBox(config provider.Config) (provider.Client, error) { return torbox.New(config) }
