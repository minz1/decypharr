package runtime_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/runtime"
)

const publicHost = "93.184.216.34"

func resolving(addresses map[string][]string) runtime.DownloadOption {
	return runtime.WithResolver(func(_ context.Context, host string) ([]netip.Addr, error) {
		var out []netip.Addr
		for _, address := range addresses[host] {
			out = append(out, netip.MustParseAddr(address))
		}
		if len(out) == 0 {
			return nil, errors.New("no such host")
		}
		return out, nil
	})
}

type dialled struct {
	target string
	asked  []string
}

func (d *dialled) option() runtime.DownloadOption {
	return runtime.WithDialer(func(ctx context.Context, network, address string) (net.Conn, error) {
		d.asked = append(d.asked, address)
		return new(net.Dialer).DialContext(ctx, network, d.target)
	})
}

func fetch(tb testing.TB, link string, options ...runtime.DownloadOption) (string, error) {
	tb.Helper()
	var into strings.Builder
	err := runtime.NewHTTPDownloader(options...).Download(
		tb.Context(), runtime.DownloadRequest{Link: link}, &into)
	return into.String(), err
}

func cdn(tb testing.TB) *dialled {
	tb.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/file":
			_, _ = io.WriteString(w, "content")
		case "/moved":
			http.Redirect(w, r, "http://mirror.example/file", http.StatusFound)
		case "/inside":
			http.Redirect(w, r, "http://127.0.0.1:8080/file", http.StatusFound)
		case "/named":
			http.Redirect(w, r, "http://inside.example/file", http.StatusFound)
		case "/scheme":
			http.Redirect(w, r, "ftp://mirror.example/file", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			w.WriteHeader(http.StatusGone)
		}
	}))
	tb.Cleanup(server.Close)
	return &dialled{target: server.Listener.Addr().String()}
}

func TestALinkIsFetchedFromAPublicAddress(t *testing.T) {
	t.Parallel()
	for _, page := range []string{"/file", "/moved"} {
		site := cdn(t)
		names := resolving(map[string][]string{"cdn.example": {publicHost}, "mirror.example": {"93.184.216.35"}})
		text, err := fetch(t, "http://cdn.example"+page, names, site.option())
		if err != nil || text != "content" {
			t.Errorf("%s = %q, %v", page, text, err)
		}
		if !slices.Contains(site.asked, publicHost+":80") {
			t.Errorf("%s dialled %q", page, site.asked)
		}
	}
}

func TestALinkNeverReachesAnAddressThatIsNotPublic(t *testing.T) {
	t.Parallel()
	for _, address := range []string{
		"127.0.0.1", "10.0.0.5", "172.16.3.4", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0",
		"198.51.100.7", "::1", "fe80::1", "fd00::1", "::ffff:127.0.0.1", "::ffff:192.168.1.1",
	} {
		site := cdn(t)
		names := resolving(map[string][]string{"cdn.example": {publicHost, address}})
		if text, err := fetch(t, "http://cdn.example/file", names, site.option()); err == nil {
			t.Errorf("a host at %s answered %q", address, text)
		}
		literal := "http://" + net.JoinHostPort(address, "80") + "/file"
		if text, err := fetch(t, literal, names, site.option()); err == nil {
			t.Errorf("%s answered %q", literal, text)
		}
		if len(site.asked) != 0 {
			t.Errorf("dialled %q for %s", site.asked, address)
		}
	}
}

func TestALinkNeverReachesThisMachine(t *testing.T) {
	t.Parallel()
	site := cdn(t)
	local := runtime.WithLocalAddrs(func() ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr(publicHost)}, nil
	})
	names := resolving(map[string][]string{"cdn.example": {publicHost}})
	if text, err := fetch(t, "http://cdn.example/file", names, site.option(), local); err == nil {
		t.Errorf("this machine answered %q", text)
	}
	unknown := runtime.WithLocalAddrs(func() ([]netip.Addr, error) { return nil, errors.New("no interfaces") })
	if text, err := fetch(t, "http://cdn.example/file", names, site.option(), unknown); err == nil {
		t.Errorf("answered %q without knowing the local addresses", text)
	}
	if len(site.asked) != 0 {
		t.Errorf("dialled %q", site.asked)
	}
}

func TestARedirectIsCheckedLikeTheLink(t *testing.T) {
	t.Parallel()
	for _, page := range []string{"/inside", "/named", "/scheme", "/loop"} {
		site := cdn(t)
		names := resolving(map[string][]string{
			"cdn.example": {publicHost}, "mirror.example": {publicHost}, "inside.example": {"192.168.1.1"},
		})
		if text, err := fetch(t, "http://cdn.example"+page, names, site.option()); err == nil {
			t.Errorf("%s answered %q", page, text)
		}
		if slices.ContainsFunc(site.asked, func(to string) bool { return !strings.HasPrefix(to, publicHost) }) {
			t.Errorf("%s dialled %q", page, site.asked)
		}
	}
}

func TestTheLinkDownloaderKeepsTheLinkOutOfItsErrors(t *testing.T) {
	t.Parallel()
	site := cdn(t)
	names := resolving(map[string][]string{"cdn.example": {publicHost}})
	unreachable := runtime.WithDialer(func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("connection refused")
	})
	for name, attempt := range map[string]struct {
		link   string
		dialer runtime.DownloadOption
	}{
		"gone":        {"http://cdn.example/token", site.option()},
		"unreachable": {"http://cdn.example/token", unreachable},
		"nonsense":    {"http://\x7f/token", site.option()},
		"scheme":      {"file:///token", site.option()},
	} {
		if _, err := fetch(
			t,
			attempt.link,
			names,
			attempt.dialer,
		); err == nil ||
			strings.Contains(err.Error(), "token") {
			t.Errorf("%s = %v", name, err)
		}
	}
}
