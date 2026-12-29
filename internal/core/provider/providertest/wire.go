package providertest

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/provider"
)

const (
	AccountID = "account-1"
	APIKey    = "secret-api-key"
	anyRoute  = "*"
)

func Epoch() time.Time { return time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC) }

type Reply struct {
	Status int
	Body   string
	Header map[string]string
	Reset  bool
}

type Routes map[string][]Reply

func OK(body string) Reply { return Reply{Status: http.StatusOK, Body: body} }

func Status(status int, body string) Reply { return Reply{Status: status, Body: body} }

func Redirect(to string) Reply {
	return Reply{Status: http.StatusFound, Header: map[string]string{"Location": to}}
}

func Reset() Reply { return Reply{Reset: true} }

func Number(n int) string { return strconv.Itoa(n) }

func Join(items []string) string { return strings.Join(items, ",") }

func (r Routes) With(extra Routes) Routes {
	merged := Routes{}
	for _, routes := range []Routes{r, extra} {
		maps.Copy(merged, routes)
	}
	return merged
}

type Received struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   string
}

type Wire struct {
	server *httptest.Server
	routes Routes

	mu       sync.Mutex
	served   map[string]int
	requests []Received
}

func Serve(tb testing.TB, routes Routes) *Wire {
	tb.Helper()
	w := &Wire{routes: routes, served: map[string]int{}}
	w.server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		reply, ok := w.next(r)
		switch {
		case !ok:
			tb.Errorf("unexpected request %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			rw.WriteHeader(http.StatusTeapot)
		case reply.Reset:
			panic(http.ErrAbortHandler)
		default:
			for name, value := range reply.Header {
				rw.Header().Set(name, value)
			}
			rw.WriteHeader(reply.Status)
			_, _ = io.WriteString(rw, reply.Body)
		}
	}))
	tb.Cleanup(w.server.Close)
	return w
}

func (w *Wire) next(r *http.Request) (Reply, bool) {
	body, _ := io.ReadAll(r.Body)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.requests = append(w.requests, Received{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone(), Body: string(body),
	})
	exact := r.Method + " " + r.URL.Path
	for _, key := range []string{exact + "?" + r.URL.RawQuery, exact, anyRoute} {
		if replies := w.routes[key]; len(replies) > 0 {
			at := min(w.served[key], len(replies)-1)
			w.served[key]++
			return replies[at], true
		}
	}
	return Reply{}, false
}

func (w *Wire) Config() provider.Config {
	return provider.Config{
		AccountID: AccountID,
		APIKey:    APIKey,
		BaseURL:   w.server.URL,
		HTTP:      w.server.Client(),
		Now:       Epoch,
		Wait:      func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
}

func (w *Wire) Requests(route string) []Received {
	method, path, _ := strings.Cut(route, " ")
	path, query, exact := strings.Cut(path, "?")
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(w.requests), func(r Received) bool {
		return r.Method != method || r.Path != path || (exact && r.Query != query)
	})
}

func (w *Wire) requestsSeen() []Received {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.requests)
}

func (w *Wire) Total() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.requests)
}
