package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
)

const (
	dialTimeout    = 10 * time.Second
	headerTimeout  = time.Minute
	maxRedirects   = 5
	blockedAddress = "the address is not public"
)

type DownloadOption func(*publicDialer)

type publicDialer struct {
	resolve    func(ctx context.Context, host string) ([]netip.Addr, error)
	dial       func(ctx context.Context, network, address string) (net.Conn, error)
	localAddrs func() ([]netip.Addr, error)
}

func WithResolver(resolve func(context.Context, string) ([]netip.Addr, error)) DownloadOption {
	return func(d *publicDialer) { d.resolve = resolve }
}

func WithDialer(dial func(context.Context, string, string) (net.Conn, error)) DownloadOption {
	return func(d *publicDialer) { d.dial = dial }
}

func WithLocalAddrs(local func() ([]netip.Addr, error)) DownloadOption {
	return func(d *publicDialer) { d.localAddrs = local }
}

func publicClient(options []DownloadOption) *http.Client {
	plain := &net.Dialer{Timeout: dialTimeout}
	guard := &publicDialer{
		resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		dial: plain.DialContext, localAddrs: interfaceAddrs,
	}
	for _, option := range options {
		option(guard)
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: guard.connect, TLSHandshakeTimeout: dialTimeout, ResponseHeaderTimeout: headerTimeout,
			ForceAttemptHTTP2: true, IdleConnTimeout: headerTimeout,
		},
		CheckRedirect: checkRedirect,
	}
}

func (d *publicDialer) connect(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := d.addresses(ctx, host)
	if err != nil {
		return nil, err
	}
	locals, err := d.localAddrs()
	if err != nil {
		return nil, fmt.Errorf("read the local addresses: %w", err)
	}
	for _, candidate := range addresses {
		if !isPublic(candidate) || slices.Contains(locals, candidate) {
			return nil, errors.New(blockedAddress)
		}
	}
	var failures []error
	for _, candidate := range addresses {
		conn, dialErr := d.dial(ctx, network, net.JoinHostPort(candidate.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		failures = append(failures, dialErr)
	}
	return nil, errors.Join(failures...)
}

func (d *publicDialer) addresses(ctx context.Context, host string) ([]netip.Addr, error) {
	found := []netip.Addr{}
	if literal, err := netip.ParseAddr(host); err == nil {
		found = append(found, literal)
	} else if found, err = d.resolve(ctx, host); err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, errors.New("the host has no address")
	}
	out := make([]netip.Addr, 0, len(found))
	for _, address := range found {
		out = append(out, address.Unmap())
	}
	return out, nil
}

func interfaceAddrs() ([]netip.Addr, error) {
	raw, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(raw))
	for _, address := range raw {
		if prefix, parseErr := netip.ParsePrefix(address.String()); parseErr == nil {
			out = append(out, prefix.Addr().Unmap().WithZone(""))
		}
	}
	return out, nil
}

func isPublic(address netip.Addr) bool {
	if !address.IsGlobalUnicast() || address.IsPrivate() {
		return false
	}
	if address.Is6() && !netip.MustParsePrefix("2000::/3").Contains(address) {
		return false
	}
	return !slices.ContainsFunc([]string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "240.0.0.0/4", "2001::/32", "2001:db8::/32", "2002::/16",
	}, func(reserved string) bool { return netip.MustParsePrefix(reserved).Contains(address) })
}

func checkRedirect(request *http.Request, via []*http.Request) error {
	if scheme := strings.ToLower(request.URL.Scheme); scheme != "http" && scheme != "https" {
		return errors.New("redirected to a scheme other than http or https")
	}
	if len(via) > maxRedirects {
		return errors.New("too many redirects")
	}
	for _, header := range []string{"Authorization", "Cookie", "Referer"} {
		request.Header.Del(header)
	}
	return nil
}
