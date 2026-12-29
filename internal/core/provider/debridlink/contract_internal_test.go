package debridlink

import (
	"net/http"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
)

const (
	infoRoute = "GET /seedbox/list?ids=DL1"
	listRoute = "GET /seedbox/list?page=0&perPage=100"
	nextRoute = "GET /seedbox/list?page=1&perPage=100"
	addRoute  = "POST /seedbox/add"
)

func build(config provider.Config) (provider.Client, error) { return New(config) }

func value(body string) providertest.Reply {
	return providertest.OK(`{"success":true,"value":` + body + `}`)
}

func failure(code string) providertest.Reply {
	return providertest.Status(http.StatusBadRequest, `{"success":false,"error":"`+code+`"}`)
}

func entry(id string, status, percent int, link string) string {
	return `{"id":"` + id + `","name":"Release","hashString":"0123","status":` + providertest.Number(status) +
		`,"downloadPercent":` + providertest.Number(percent) + `,"totalSize":10,"created":1796119200,` +
		`"files":[{"id":"F1","name":"a.mkv","size":10,"downloadUrl":"` + link + `"}]}`
}

func list(ids ...string) providertest.Reply {
	items := make([]string, len(ids))
	for i, id := range ids {
		items[i] = entry(id, 4, 0, "")
	}
	return value("[" + providertest.Join(items) + "]")
}

func added(body string) providertest.Routes {
	return providertest.Routes{addRoute: {value(body)}}
}

func refusal(code string) providertest.Routes {
	return providertest.Routes{addRoute: {failure(code)}}
}

func contract() providertest.Contract {
	at := func(reply providertest.Reply) providertest.Routes { return providertest.Routes{infoRoute: {reply}} }
	info := func(status, percent int, link string) providertest.Routes {
		return at(value("[" + entry("DL1", status, percent, link) + "]"))
	}
	absent := func(first providertest.Reply) providertest.Routes {
		return at(value("[]")).With(providertest.Routes{listRoute: {first}, nextRoute: {value("[]")}})
	}
	return providertest.Contract{
		Name: "debridlink", New: build, ID: "DL1",
		Queued:      info(3, 0, ""),
		Downloading: info(4, 50, ""),
		Finalizing:  info(100, 100, ""),
		Ready:       info(100, 100, "https://dl.example/a.mkv"),
		ReadyLinks:  []string{"https://dl.example/a.mkv"},
		Dead:        at(failure("fileNotAvailable")),
		Gone:        absent(list("OTHER")),
		Listed:      absent(list("OTHER", "DL1")),
		Redirected: absent(providertest.Redirect("/moved")).With(providertest.Routes{
			"GET /moved": {value("[]")},
		}),
		Empty:     absent(providertest.Status(http.StatusNoContent, "")),
		Accepted:  added(entry("DL1", 4, 0, "")),
		Throttled: refusal("maxTorrent"),
		Blocked:   refusal("notAddTorrent"),
		NotCached: added(entry("DL1", 4, 0, "")),
		Unnamed:   added(entry("", 100, 100, "")),
		Zero:      added(entry("0", 100, 100, "")),
		List: providertest.Routes{
			listRoute: {list("DL1", "DL2")}, nextRoute: {value("[]")},
		},
		ListIDs:     []string{"DL1", "DL2"},
		ListRoute:   listRoute,
		Remove:      provider.Client.DeleteTorrent,
		DeleteRoute: "DELETE /seedbox/DL1/remove",
		Blamed: []string{
			`{"success":false,"error":"fileNotAvailable"}`,
			`{"success":false,"error":"maxTorrent"}`,
			`{"success":false,"error":"badId"}`,
		},
		Deleted: value(`["DL1"]`),
	}
}

func TestContract(t *testing.T) {
	t.Parallel()
	providertest.Run(t, contract())
}
