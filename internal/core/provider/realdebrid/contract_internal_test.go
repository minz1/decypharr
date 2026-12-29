package realdebrid

import (
	"net/http"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
)

const (
	infoRoute   = "GET /torrents/info/AB1"
	listRoute   = "GET /torrents"
	addRoute    = "POST /torrents/addMagnet"
	selectRoute = "POST /torrents/selectFiles/AB1"
)

func build(config provider.Config) (provider.Client, error) { return New(config) }

func info(status string, progress int, links string) providertest.Reply {
	return providertest.OK(`{"id":"AB1","filename":"Release","hash":"0123","bytes":10,"progress":` +
		providertest.Number(progress) + `,"status":"` + status + `",` +
		`"files":[{"id":1,"path":"/a.mkv","bytes":10,"selected":1}],"links":` + links + `}`)
}

func listing(total string, rows ...string) providertest.Reply {
	reply := providertest.OK("[" + providertest.Join(rows) + "]")
	reply.Header = map[string]string{"X-Total-Count": total}
	return reply
}

func row(id string) string {
	return `{"id":"` + id + `","filename":"Release","hash":"0123","bytes":10,"status":"downloaded",` +
		`"added":"2026-12-01T10:00:00.000Z"}`
}

func gone() providertest.Reply {
	return providertest.Status(http.StatusNotFound, `{"error":"unknown_ressource","error_code":7}`)
}

func added(body string) providertest.Routes {
	return providertest.Routes{addRoute: {providertest.Status(http.StatusCreated, body)}}
}

func refusal(status int, code string) providertest.Routes {
	return providertest.Routes{addRoute: {providertest.Status(status, `{"error":"x","error_code":`+code+`}`)}}
}

func contract() providertest.Contract {
	at := func(reply providertest.Reply) providertest.Routes { return providertest.Routes{infoRoute: {reply}} }
	absent := func(list providertest.Reply) providertest.Routes {
		return providertest.Routes{infoRoute: {gone()}, listRoute: {list}}
	}
	accepted := added(`{"id":"AB1","uri":""}`)
	ready := info("downloaded", 100, `["https://real-debrid.example/d/1"]`)
	return providertest.Contract{
		Name: "realdebrid", New: build, ID: "AB1",
		Queued:      at(info("queued", 0, `[]`)),
		Downloading: at(info("downloading", 50, `[]`)),
		Finalizing:  at(info("downloaded", 100, `[]`)),
		Ready:       at(ready),
		ReadyLinks:  []string{"https://real-debrid.example/d/1"},
		Dead:        at(info("dead", 0, `[]`)),
		Gone:        absent(listing("1", row("OTHER"))),
		Listed:      absent(listing("2", row("OTHER"), row("AB1"))),
		Redirected: absent(providertest.Redirect("/moved")).With(providertest.Routes{
			"GET /moved": {listing("1", row("OTHER"))},
		}),
		Empty:     absent(providertest.Status(http.StatusNoContent, "")),
		Accepted:  accepted.With(at(info("downloading", 0, `[]`))),
		Throttled: refusal(http.StatusBadRequest, "21"),
		Blocked:   refusal(http.StatusUnavailableForLegalReasons, "35"),
		NotCached: accepted.With(providertest.Routes{
			infoRoute:   {info("waiting_files_selection", 0, `[]`), info("downloading", 0, `[]`)},
			selectRoute: {providertest.Status(http.StatusNoContent, "")},
		}),
		Unnamed:     added(`{"id":"","uri":""}`),
		Zero:        added(`{"id":"0","uri":""}`),
		List:        providertest.Routes{listRoute: {listing("2", row("AB1"), row("CD2"))}},
		ListIDs:     []string{"AB1", "CD2"},
		ListRoute:   listRoute,
		Remove:      provider.Client.DeleteTorrent,
		DeleteRoute: "DELETE /torrents/delete/AB1",
		Blamed: []string{
			`{"error":"infringing_file","error_code":35}`,
			`{"error":"too_many_active_downloads","error_code":21}`,
			`{"error":"unknown_ressource","error_code":7}`,
		},
		Deleted: providertest.Status(http.StatusNoContent, ""),
	}
}

func TestContract(t *testing.T) {
	t.Parallel()
	providertest.Run(t, contract())
}
