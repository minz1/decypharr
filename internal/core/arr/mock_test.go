package arr_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const apiKey = "secret-arr-key"

type reply struct {
	status   int
	body     string
	location string
}

func status(code int) reply { return reply{status: code} }

func ok(body string) reply { return reply{status: http.StatusOK, body: body} }

type received struct {
	route string
	query string
	body  string
	key   string
}

type mockArr struct {
	server *httptest.Server
	mu     sync.Mutex
	routes map[string]reply
	seen   []received
}

func serve(tb testing.TB, routes map[string]reply) *mockArr {
	tb.Helper()
	m := &mockArr{routes: routes}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		route := r.Method + " " + r.URL.Path
		m.mu.Lock()
		m.seen = append(m.seen, received{route, r.URL.RawQuery, string(body), r.Header.Get("X-Api-Key")})
		answer, known := m.routes[route]
		m.mu.Unlock()
		if !known {
			answer = status(http.StatusTeapot)
		}
		if answer.location != "" {
			w.Header().Set("Location", answer.location)
		}
		w.WriteHeader(answer.status)
		_, _ = io.WriteString(w, answer.body)
	}))
	tb.Cleanup(m.server.Close)
	return m
}

func (m *mockArr) requests() []received {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.seen)
}

func (m *mockArr) routesSeen() []string {
	var out []string
	for _, r := range m.requests() {
		out = append(out, r.route)
	}
	return out
}

func (m *mockArr) client(tb testing.TB, kind profile.ArrType) *arr.Client {
	tb.Helper()
	return newClient(tb, kind, m.server.URL, &http.Client{})
}

func newClient(tb testing.TB, kind profile.ArrType, host string, doer arr.Doer) *arr.Client {
	tb.Helper()
	client, err := arr.NewClient(arr.Config{
		Name: "arr-" + string(kind), Type: kind, Host: host, APIKey: apiKey, HTTP: doer, Logger: zerolog.Nop(),
	})
	if err != nil {
		tb.Fatal(err)
	}
	return client
}

func rejected() outcome.ReleaseVerdict {
	placement := outcome.PlacementContext{Provider: "realdebrid"}
	return outcome.VerdictOnRelease(outcome.ProviderRejected(placement, "infringing"))
}

func history(records ...string) reply {
	return ok(`{"totalRecords":` + itoa(len(records)) + `,"records":[` + strings.Join(records, ",") + `]}`)
}

func expectKind(tb testing.TB, got arr.DeliveryResult, want arr.DeliveryKind) {
	tb.Helper()
	if got.Kind != want {
		tb.Errorf("result = %v (%q), want %v", got.Kind, got.Reason, want)
	}
	if strings.Contains(got.Reason, apiKey) {
		tb.Errorf("the reason leaks the API key: %q", got.Reason)
	}
}
