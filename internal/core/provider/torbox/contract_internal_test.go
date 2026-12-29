package torbox

import (
	"net/http"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
)

const (
	infoRoute   = "GET /api/torrents/mylist?bypass_cache=true&id=42"
	listRoute   = "GET /api/torrents/mylist?bypass_cache=true&offset=0"
	cachedRoute = "GET /api/torrents/checkcached"
	addRoute    = "POST /api/torrents/createtorrent"
	queueRoute  = "GET /api/queued/getqueued"
)

func build(config provider.Config) (provider.Client, error) { return New(config) }

func data(body string) providertest.Reply {
	return providertest.OK(`{"success":true,"error":null,"detail":"","data":` + body + `}`)
}

func info(state, progress string, finished bool, files string) providertest.Reply {
	done := "false"
	if finished {
		done = "true"
	}
	return data(`{"id":42,"hash":"0123","name":"Release","size":10,"download_state":"` + state + `",` +
		`"progress":` + progress + `,"download_finished":` + done + `,"files":` + files + `}`)
}

const oneFile = `[{"id":0,"name":"Release/a.mkv","size":10}]`

func rows(ids ...string) providertest.Reply {
	items := make([]string, len(ids))
	for i, id := range ids {
		items[i] = `{"id":` + id + `,"hash":"0123","name":"Release","size":10,"created_at":"2026-12-01T10:00:00Z"}`
	}
	return data("[" + providertest.Join(items) + "]")
}

func pages(first providertest.Reply) providertest.Routes {
	return providertest.Routes{
		listRoute: {first},
		"GET /api/torrents/mylist?bypass_cache=true&offset=1": {data("[]")},
		"GET /api/torrents/mylist?bypass_cache=true&offset=2": {data("[]")},
	}
}

func added(cached, body string) providertest.Routes {
	return providertest.Routes{cachedRoute: {data(cached)}, addRoute: {data(body)}, queueRoute: {data("[]")}}
}

func refusal(code string) providertest.Routes {
	return providertest.Routes{
		addRoute: {providertest.Status(http.StatusBadRequest, `{"success":false,"error":"`+code+`","detail":"x"}`)},
	}
}

func contract() providertest.Contract {
	const cached = `{"0123456789abcdef0123456789abcdef01234567":{"size":10}}`
	at := func(reply providertest.Reply) providertest.Routes { return providertest.Routes{infoRoute: {reply}} }
	absent := func(list providertest.Routes) providertest.Routes {
		return at(data("null")).With(list)
	}
	return providertest.Contract{
		Name: "torbox", New: build, ID: "42",
		Queued:      at(info("queuedDL", "0", false, "[]")),
		Downloading: at(info("downloading", "0.5", false, oneFile)),
		Finalizing:  at(info("uploading", "1", true, "[]")),
		Ready:       at(info("cached", "1", true, oneFile)),
		ReadyLinks:  []string{"torbox://42/0"},
		Dead:        at(info("failed (tracker)", "0", false, "[]")),
		Gone:        absent(pages(rows("7"))),
		Listed:      absent(pages(rows("7", "42"))),
		Redirected: absent(pages(providertest.Redirect("/moved"))).With(providertest.Routes{
			"GET /moved": {data("[]")},
		}),
		Empty:     absent(pages(providertest.Status(http.StatusNoContent, ""))),
		Accepted:  added(cached, `{"torrent_id":42,"hash":"0123"}`),
		Throttled: refusal("ACTIVE_LIMIT"),
		Blocked:   refusal("BOZO_TORRENT"),
		NotCached: added("{}", `{"torrent_id":42}`),
		Unnamed:   added(cached, `{"hash":"0123"}`),
		Zero:      added(cached, `{"torrent_id":0}`),
		List: pages(rows("42", "43")).With(providertest.Routes{
			"GET /api/torrents/mylist?bypass_cache=true&offset=2": {data("[]")},
		}),
		ListIDs:     []string{"42", "43"},
		ListRoute:   listRoute,
		Remove:      provider.Client.DeleteTorrent,
		DeleteRoute: "POST /api/torrents/controltorrent",
		Blamed: []string{
			`{"success":false,"error":"BOZO_TORRENT","data":{"torrent_id":42,"queued_id":5}}`,
			`{"success":false,"error":"ACTIVE_LIMIT"}`,
			`{"success":false,"error":"ITEM_NOT_FOUND"}`,
		},
		Deleted: data("null"),
	}
}

func TestContract(t *testing.T) {
	t.Parallel()
	providertest.Run(t, contract())
}
