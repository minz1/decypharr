package api_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/api"
)

const publicAddress = "93.184.215.14"

type wire struct {
	fetcher api.Fetcher
	dialed  *atomic.Int64
}

func wireTo(server *httptest.Server, resolved ...string) wire {
	if len(resolved) == 0 {
		resolved = []string{publicAddress}
	}
	dialed := new(atomic.Int64)
	var dialer net.Dialer
	return wire{dialed: dialed, fetcher: api.NewFetcher("agent/1",
		api.WithResolver(func(context.Context, string) ([]netip.Addr, error) {
			out := make([]netip.Addr, 0, len(resolved))
			for _, text := range resolved {
				out = append(out, netip.MustParseAddr(text))
			}
			return out, nil
		}),
		api.WithDialer(func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialed.Add(1)
			return dialer.DialContext(ctx, network, server.Listener.Addr().String())
		}),
	)}
}

func refused(err error) bool {
	_, ok := errors.AsType[*api.BlockedAddressError](err)
	return ok
}

func TestFetchRefusesAddressesThatAreNotPublic(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "secret")
	}))
	t.Cleanup(server.Close)
	for _, address := range []string{
		"127.0.0.1", "127.8.9.1", "10.1.2.3", "172.16.0.1", "172.31.255.255", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "0.0.0.0", "0.1.2.3", "192.0.0.8", "198.18.0.1", "224.0.0.1", "240.0.0.1",
		"255.255.255.255", "::1", "::", "fc00::1", "fd00:ec2::254", "fe80::1", "ff02::1", "64:ff9b::7f00:1",
		"2002:7f00:1::1", "2001::1", "2001:db8::1",
	} {
		literal := wireTo(server)
		target := "http://" + net.JoinHostPort(address, "80") + "/"
		if _, err := literal.fetcher.Get(context.Background(), target, 100); !refused(err) {
			t.Errorf("literal %s: %v", address, err)
		}
		named := wireTo(server, publicAddress, address)
		if _, err := named.fetcher.Get(context.Background(), "http://indexer.test/", 100); !refused(err) {
			t.Errorf("resolved %s: %v", address, err)
		}
		if literal.dialed.Load()+named.dialed.Load() != 0 {
			t.Errorf("%s was dialed", address)
		}
	}
	mapped := wireTo(server)
	for _, address := range []string{"[::ffff:127.0.0.1]", "[::ffff:" + publicAddress + "]"} {
		if _, err := mapped.fetcher.Get(context.Background(), "http://"+address+"/", 100); !refused(err) {
			t.Errorf("%s: %v", address, err)
		}
	}
	for _, address := range []string{publicAddress, "::ffff:" + publicAddress, "2606:4700::1111"} {
		if _, err := wireTo(
			server,
			address,
		).fetcher.Get(
			context.Background(),
			"http://indexer.test/",
			100,
		); err != nil {
			t.Errorf("public %s: %v", address, err)
		}
	}
}

func TestFetchRefusesLocalHostPublicInterfaceAddress(t *testing.T) {
	t.Parallel()
	dialed := new(atomic.Int64)
	fetcher := api.NewFetcher("test",
		api.WithResolver(func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(publicAddress)}, nil
		}),
		api.WithLocalAddrs(func() ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(publicAddress)}, nil
		}),
		api.WithDialer(func(context.Context, string, string) (net.Conn, error) {
			dialed.Add(1)
			return nil, errors.New("should not dial")
		}),
	)
	if _, err := fetcher.Get(t.Context(), "http://indexer.test/", 100); !refused(err) {
		t.Errorf("local public interface IP: %v, want BlockedAddressError", err)
	}
	if dialed.Load() != 0 {
		t.Error("dialed a local host public interface address")
	}
}

func TestTheDefaultFetcherRefusesALocalServer(t *testing.T) {
	t.Parallel()
	hits := new(atomic.Int64)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(server.Close)
	local := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
	for _, target := range []string{server.URL, local} {
		if _, err := api.NewFetcher("").Get(context.Background(), target, 100); !refused(err) {
			t.Errorf("%s: %v", target, err)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("the local server was reached %d times", hits.Load())
	}
}

func TestRedirectsAreCheckedAndCarryNoCredentials(t *testing.T) {
	t.Parallel()
	leaked := new(atomic.Int64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/loopback":
			http.Redirect(w, r, "http://127.0.0.1/admin", http.StatusFound)
		case "/metadata":
			http.Redirect(w, r, "http://169.254.169.254/latest", http.StatusFound)
		case "/file":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/leave":
			http.Redirect(w, r, "http://elsewhere.test/land", http.StatusFound)
		case "/land":
			if r.Header.Get("Authorization")+r.Header.Get("Cookie")+r.Header.Get("Referer") != "" {
				leaked.Add(1)
			}
			_, _ = io.WriteString(w, "ok")
		}
	}))
	t.Cleanup(server.Close)
	for _, path := range []string{"/loopback", "/metadata"} {
		c := wireTo(server)
		_, err := c.fetcher.Get(context.Background(), "http://indexer.test"+path, 100)
		if !refused(err) || c.dialed.Load() != 1 {
			t.Errorf("%s: %v after %d dials", path, err, c.dialed.Load())
		}
	}
	c := wireTo(server)
	if _, err := c.fetcher.Get(context.Background(), "http://indexer.test/file", 100); err == nil {
		t.Error("followed a redirect to a file")
	}
	loop := wireTo(server)
	_, err := loop.fetcher.Get(context.Background(), "http://indexer.test/loop", 100)
	if err == nil || loop.dialed.Load() != 6 {
		t.Errorf("redirect cap: %v after %d requests", err, loop.dialed.Load())
	}
	if _, err = c.fetcher.Get(context.Background(), "http://user:pass@indexer.test/leave?apikey=k", 100); err != nil {
		t.Fatal(err)
	}
	if leaked.Load() != 0 {
		t.Error("credentials followed the redirect")
	}
}
