package premiumize

import (
	"net/http"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/providertest"
)

const (
	listRoute   = "GET /api/transfer/list"
	folderRoute = "GET /api/folder/list?id=F1"
	cacheRoute  = "POST /api/cache/check"
	addRoute    = "POST /api/transfer/create"
)

func build(config provider.Config) (provider.Client, error) { return New(config) }

func success(body string) providertest.Reply {
	return providertest.OK(`{"status":"success"` + body + `}`)
}

func refused(code string) providertest.Reply {
	return providertest.OK(`{"status":"error","message":"x","code":"` + code + `"}`)
}

func transfers(items ...string) providertest.Reply {
	return success(`,"transfers":[` + providertest.Join(items) + `]`)
}

func entry(id, status, progress string) string {
	return `{"id":"` + id + `","name":"Release","status":"` + status + `","progress":` + progress +
		`,"folder_id":"F1","file_id":null}`
}

func folder(link string) providertest.Reply {
	return success(`,"content":[{"id":"I1","name":"a.mkv","type":"file","size":10,"link":"` + link + `"}]`)
}

func added(cached, body string) providertest.Routes {
	return providertest.Routes{
		cacheRoute: {success(`,"response":[` + cached + `]`)},
		addRoute:   {providertest.OK(body)},
	}
}

func contract() providertest.Contract {
	at := func(status, progress, link string) providertest.Routes {
		return providertest.Routes{
			listRoute:   {transfers(entry("TR1", status, progress))},
			folderRoute: {folder(link)},
		}
	}
	list := func(replies ...providertest.Reply) providertest.Routes {
		return providertest.Routes{listRoute: replies}
	}
	other := transfers(entry("TR2", "running", "0"))
	const created = `{"status":"success","id":"TR1","name":"Release"}`
	return providertest.Contract{
		Name: "premiumize", New: build, ID: "TR1",
		Queued:      at("queued", "0", ""),
		Downloading: at("running", "0.5", ""),
		Finalizing:  at("finished", "1", ""),
		Ready:       at("finished", "1", "https://pm.example/a.mkv"),
		ReadyLinks:  []string{"premiumize://I1"},
		Dead:        at("banned", "0", ""),
		Gone:        list(other),
		Listed:      list(other, transfers(entry("TR1", "running", "0"))),
		Redirected: list(providertest.Redirect("/moved")).With(providertest.Routes{
			"GET /moved": {other},
		}),
		Empty:     list(providertest.Status(http.StatusNoContent, "")),
		Accepted:  added("true", created),
		Throttled: added("true", `{"status":"error","code":"account_limit_reached","message":"x"}`),
		Blocked:   added("true", `{"status":"error","code":"permanent_error","message":"x"}`),
		NotCached: added("false", created),
		Unnamed:   added("true", `{"status":"success","id":""}`),
		Zero:      added("true", `{"status":"success","id":"0"}`),
		List:      list(transfers(entry("TR1", "running", "0"), entry("TR2", "queued", "0"))),
		ListIDs:   []string{"TR1", "TR2"},
		ListRoute: listRoute, ListingIsInfo: true,
		Remove:      provider.Client.DeleteTorrent,
		DeleteRoute: "POST /api/transfer/delete",
		Blamed: []string{
			`{"status":"error","code":"permanent_error"}`,
			`{"status":"error","code":"account_limit_reached"}`,
			`{"status":"error","code":"not_found"}`,
		},
		Deleted: success(""),
	}
}

func TestContract(t *testing.T) {
	t.Parallel()
	providertest.Run(t, contract())
}
