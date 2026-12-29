package provider

import (
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

type nopDoer struct{}

func (nopDoer) Do(*http.Request) (*http.Response, error) { return nil, http.ErrHandlerTimeout }

func valid() Config {
	return Config{AccountID: "account-1", APIKey: "key", HTTP: nopDoer{}}
}

func TestNewBaseRefusesAHalfBuiltConfig(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(*Config){
		"no account":      func(c *Config) { c.AccountID = "" },
		"no key":          func(c *Config) { c.APIKey = "" },
		"no http":         func(c *Config) { c.HTTP = nil },
		"negative window": func(c *Config) { c.SettleWindow = -time.Second },
	} {
		config := valid()
		spoil(&config)
		if _, err := NewBase(config, "provider", "https://example.invalid"); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestNewBaseFillsDefaults(t *testing.T) {
	t.Parallel()
	base, err := NewBase(valid(), "provider", "https://example.invalid")
	if err != nil {
		t.Fatal(err)
	}
	if base.Provider() != "provider" || base.AccountID() != "account-1" || base.Key() != "key" {
		t.Fatalf("provider=%q account=%q", base.Provider(), base.AccountID())
	}
	if base.config.SettleWindow != DefaultSettleWindow || base.config.BaseURL != "https://example.invalid" {
		t.Fatalf("config = %+v", base.config)
	}
}

func TestMagnetLink(t *testing.T) {
	t.Parallel()
	cases := []struct {
		request SubmitRequest
		want    string
	}{
		{SubmitRequest{Magnet: "magnet:given", InfoHash: "abc"}, "magnet:given"},
		{SubmitRequest{InfoHash: "abc"}, "magnet:?xt=urn:btih:abc"},
		{SubmitRequest{InfoHash: "abc", Name: "A B&c"}, "magnet:?xt=urn:btih:abc&dn=A+B%26c"},
		{SubmitRequest{Name: "only a name"}, ""},
	}
	for _, tc := range cases {
		if got := tc.request.MagnetLink(); got != tc.want {
			t.Errorf("%+v: got %q, want %q", tc.request, got, tc.want)
		}
	}
	if (SubmitRequest{}).Submittable() || !(SubmitRequest{TorrentBytes: []byte("x")}).Submittable() {
		t.Error("submittable is wrong")
	}
}

func TestFractionStaysBetweenZeroAndOne(t *testing.T) {
	t.Parallel()
	cases := []struct{ done, whole, want float64 }{
		{50, 100, 0.5},
		{150, 100, 1},
		{-1, 100, 0},
		{math.NaN(), 100, 0},
		{1, 0, 0},
		{1, -1, 0},
	}
	for _, tc := range cases {
		if got := Fraction(tc.done, tc.whole); got != tc.want {
			t.Errorf("Fraction(%v, %v) = %v, want %v", tc.done, tc.whole, got, tc.want)
		}
	}
}

func TestClassifyStatus(t *testing.T) {
	t.Parallel()
	want := map[int]FaultKind{
		200: FaultNone, 204: FaultNone,
		302: FaultTransient, 400: FaultTransient, 408: FaultTransient, 429: FaultTransient,
		500: FaultTransient, 520: FaultTransient, 525: FaultTransient,
		401: FaultAccount, 403: FaultAccount, 404: FaultMissing, 451: FaultRejected,
	}
	for status, kind := range want {
		if got := ClassifyStatus(status); got != kind {
			t.Errorf("status %d: got %v, want %v", status, got, kind)
		}
	}
}

func TestFilesSurviveTheSnapshot(t *testing.T) {
	t.Parallel()
	files := []File{
		NewFile("1", "Show/Season 1/e1.mkv", 10, "https://example.invalid/1"),
		NewFile("2", "Show/Season 2/e1.mkv", 20, ""),
	}
	AssignNames(files)
	if files[0].Name == files[1].Name {
		t.Fatalf("clashing names: %q", files[0].Name)
	}
	encoded, err := EncodeFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeFiles(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(files, decoded, func(a, b File) bool {
		return a.ID == b.ID && a.Name == b.Name && a.Path == b.Path && a.Size == b.Size && a.Link == b.Link
	}) {
		t.Fatalf("got %+v, want %+v", decoded, files)
	}
	if empty, emptyErr := EncodeFiles(nil); emptyErr != nil || empty != "[]" {
		t.Fatalf("empty snapshot = %q, %v", empty, emptyErr)
	}
	if _, brokenErr := DecodeFiles("{"); brokenErr == nil {
		t.Fatal("want an error for broken JSON")
	}
}

func TestAListingFailureNeverCondemns(t *testing.T) {
	t.Parallel()
	scope := outcome.PlacementContext{Provider: "provider", AccountID: "account-1"}
	for kind, want := range map[FaultKind]outcome.ObservationKind{
		FaultNone:      outcome.ObsTransientError,
		FaultTransient: outcome.ObsTransientError,
		FaultThrottled: outcome.ObsTransientError,
		FaultRejected:  outcome.ObsTransientError,
		FaultMissing:   outcome.ObsTransientError,
		FaultAccount:   outcome.ObsAccountError,
	} {
		got := ListFailure(scope, Fault{Kind: kind, Reason: "why"})
		if got.Failure.Kind() != want || got.Settled || got.Reason != "why" {
			t.Errorf("fault %v: listing = %+v", kind, got)
		}
	}
}

func TestResolvedNeedsALink(t *testing.T) {
	t.Parallel()
	base, err := NewBase(valid(), "provider", "https://example.invalid")
	if err != nil {
		t.Fatal(err)
	}
	placement := base.Placement("7", time.Time{})
	for name, tc := range map[string]struct {
		link  string
		fault Fault
		want  outcome.ObservationKind
	}{
		"a link":       {"https://example.invalid/f", Fault{}, outcome.ObsReady},
		"no link":      {"", Fault{}, outcome.ObsTransientError},
		"missing file": {"", Fault{Kind: FaultMissing}, outcome.ObsTransientError},
		"refused":      {"https://example.invalid/f", Fault{Kind: FaultAccount}, outcome.ObsAccountError},
	} {
		link, got := base.Resolved(placement, tc.link, tc.fault)
		if got.Kind() != tc.want || (link != "") != (tc.want == outcome.ObsReady) {
			t.Errorf("%s: %q, %v", name, link, got)
		}
	}
}

type pointerDoer struct{}

func (*pointerDoer) Do(*http.Request) (*http.Response, error) { return nil, http.ErrHandlerTimeout }

type funcDoer func(*http.Request) (*http.Response, error)

func (f funcDoer) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewBaseRefusesATypedNilDoer(t *testing.T) {
	t.Parallel()
	for name, doer := range map[string]Doer{
		"client":  (*http.Client)(nil),
		"pointer": (*pointerDoer)(nil),
		"func":    funcDoer(nil),
		"nothing": nil,
	} {
		config := valid()
		config.HTTP = doer
		if _, err := NewBase(config, "provider", "https://example.invalid"); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestOnlyAnOpenStatusLetsTheBodyDecide(t *testing.T) {
	t.Parallel()
	for status, want := range map[int]FaultKind{
		200: FaultRejected, 400: FaultRejected, 409: FaultRejected, 422: FaultRejected,
		302: FaultTransient, 307: FaultTransient, 408: FaultTransient, 429: FaultTransient, 500: FaultTransient,
		503: FaultTransient, 509: FaultTransient, 525: FaultTransient,
		401: FaultAccount, 403: FaultAccount, 404: FaultMissing, 451: FaultRejected,
	} {
		got := Reply{Status: status}.Explain(FaultRejected, "why")
		if got.Kind != want || !strings.HasSuffix(got.Reason, "why") {
			t.Errorf("status %d: %+v, want kind %v", status, got, want)
		}
	}
	if got := (Reply{Status: 451}).Explain(FaultMissing, "why"); got.Kind != FaultRejected {
		t.Errorf("451: %+v", got)
	}
	if got := (Reply{Status: 200, Redirected: true}).Explain(FaultRejected, "why"); got.Kind != FaultTransient {
		t.Errorf("redirected: %+v", got)
	}
	if got := (Reply{Status: 200}).Explain(FaultNone, "why"); got.Kind != FaultTransient {
		t.Errorf("an unnamed envelope error: %+v", got)
	}
}
