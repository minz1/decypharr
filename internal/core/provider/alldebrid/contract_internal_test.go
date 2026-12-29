package alldebrid

import (
	"net/http"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
)

const (
	infoRoute = "GET /v4.1/magnet/status?id=42"
	listRoute = "GET /v4.1/magnet/status"
	addRoute  = "POST /v4/magnet/upload"
)

func build(config provider.Config) (provider.Client, error) { return New(config) }

func success(data string) providertest.Reply {
	return providertest.OK(`{"status":"success","data":` + data + `}`)
}

func failure(code string) providertest.Reply {
	return providertest.OK(`{"status":"error","error":{"code":"` + code + `","message":"x"}}`)
}

func magnet(code, downloaded int, files string) providertest.Reply {
	return success(`{"magnets":{"id":42,"filename":"Release","hash":"0123","size":10,"statusCode":` +
		providertest.Number(code) + `,"downloaded":` + providertest.Number(downloaded) + `,"files":` + files + `}}`)
}

func magnets(ids ...string) providertest.Reply {
	items := make([]string, len(ids))
	for i, id := range ids {
		items[i] = `{"id":` + id + `,"filename":"Release","hash":"0123","size":10,"statusCode":4}`
	}
	return success(`{"magnets":[` + providertest.Join(items) + `]}`)
}

func added(magnet string) providertest.Routes {
	return providertest.Routes{addRoute: {success(`{"magnets":[` + magnet + `]}`)}}
}

const unlinked = `[{"n":"Release","e":[{"n":"a.mkv","s":10}]}]`

func contract() providertest.Contract {
	at := func(reply providertest.Reply) providertest.Routes { return providertest.Routes{infoRoute: {reply}} }
	absent := func(list providertest.Reply) providertest.Routes {
		return providertest.Routes{infoRoute: {failure("MAGNET_INVALID_ID")}, listRoute: {list}}
	}
	return providertest.Contract{
		Name: "alldebrid", New: build, ID: "42",
		Queued:      at(magnet(0, 0, "[]")),
		Downloading: at(magnet(1, 5, "[]")),
		Finalizing:  at(magnet(4, 10, unlinked)),
		Ready:       at(magnet(4, 10, `[{"n":"Release","e":[{"n":"a.mkv","s":10,"l":"https://ad.example/f/1"}]}]`)),
		ReadyLinks:  []string{"https://ad.example/f/1"},
		Dead:        at(magnet(11, 0, "[]")),
		Gone:        absent(magnets("7")),
		Listed:      absent(magnets("7", "42")),
		Redirected: absent(providertest.Redirect("/moved")).With(providertest.Routes{
			"GET /moved": {magnets("7")},
		}),
		Empty:       absent(providertest.Status(http.StatusNoContent, "")),
		Accepted:    added(`{"id":42,"hash":"0123","ready":false}`),
		Throttled:   added(`{"error":{"code":"MAGNET_TOO_MANY_ACTIVE","message":"x"}}`),
		Blocked:     added(`{"error":{"code":"MAGNET_INVALID_URI","message":"x"}}`),
		NotCached:   added(`{"id":42,"hash":"0123","ready":false}`),
		Unnamed:     added(`{"hash":"0123","ready":true}`),
		Zero:        added(`{"id":0,"ready":true}`),
		List:        providertest.Routes{listRoute: {magnets("42", "43")}},
		ListIDs:     []string{"42", "43"},
		ListRoute:   listRoute,
		Remove:      provider.Client.DeleteTorrent,
		DeleteRoute: "GET /v4/magnet/delete",
		Blamed: []string{
			`{"status":"error","error":{"code":"MAGNET_INVALID_URI","message":"x"}}`,
			`{"status":"error","error":{"code":"MAGNET_TOO_MANY_ACTIVE","message":"x"}}`,
			`{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"x"}}`,
		},
		Deleted: success(`{"message":"deleted"}`),
	}
}

func TestContract(t *testing.T) {
	t.Parallel()
	providertest.Run(t, contract())
}
