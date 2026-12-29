package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

const (
	defaultFetchTimeout = time.Minute
	dialTimeout         = 10 * time.Second
	maxRedirects        = 5
	magnetScheme        = "magnet"
)

type Fetcher struct {
	client    *http.Client
	userAgent string
}

type Fetched struct {
	Name    string
	Content []byte
	Magnet  string
}

type BlockedAddressError struct {
	Address netip.Addr
}

func (e *BlockedAddressError) Error() string { return "the address is not public" }

type FetchOption func(*guardedDialer)

type guardedDialer struct {
	resolve    func(ctx context.Context, host string) ([]netip.Addr, error)
	dial       func(ctx context.Context, network, address string) (net.Conn, error)
	localAddrs func() ([]netip.Addr, error)
}

func WithResolver(resolve func(context.Context, string) ([]netip.Addr, error)) FetchOption {
	return func(d *guardedDialer) { d.resolve = resolve }
}

func WithDialer(dial func(context.Context, string, string) (net.Conn, error)) FetchOption {
	return func(d *guardedDialer) { d.dial = dial }
}

func WithLocalAddrs(local func() ([]netip.Addr, error)) FetchOption {
	return func(d *guardedDialer) { d.localAddrs = local }
}

func NewFetcher(userAgent string, options ...FetchOption) Fetcher {
	plain := &net.Dialer{Timeout: dialTimeout}
	guard := &guardedDialer{
		resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		dial:       plain.DialContext,
		localAddrs: hostInterfaceAddrs,
	}
	for _, option := range options {
		option(guard)
	}
	client := &http.Client{
		Timeout: defaultFetchTimeout,
		Transport: &http.Transport{
			DialContext: guard.dialPublic, TLSHandshakeTimeout: dialTimeout,
			ForceAttemptHTTP2: true, DisableKeepAlives: true,
		},
		CheckRedirect: followRedirect,
	}
	return Fetcher{client: client, userAgent: userAgent}
}

func (d *guardedDialer) dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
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
		return nil, fmt.Errorf("read local interface addresses: %w", err)
	}
	for _, candidate := range addresses {
		if !public(candidate) || slices.Contains(locals, candidate.Unmap()) {
			return nil, &BlockedAddressError{Address: candidate}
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

func hostInterfaceAddrs() ([]netip.Addr, error) {
	raw, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(raw))
	for _, addr := range raw {
		var ip net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if parsed, ok := netip.AddrFromSlice(ip); ok {
			out = append(out, parsed.Unmap())
		}
	}
	return out, nil
}

func (d *guardedDialer) addresses(ctx context.Context, host string) ([]netip.Addr, error) {
	if literal, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{literal}, nil
	}
	found, err := d.resolve(ctx, host)
	if err != nil {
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

func public(address netip.Addr) bool {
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

func followRedirect(req *http.Request, via []*http.Request) error {
	switch strings.ToLower(req.URL.Scheme) {
	case magnetScheme:
		return http.ErrUseLastResponse
	case "http", "https":
	default:
		return errors.New("redirected to a scheme other than http or https")
	}
	if len(via) > maxRedirects {
		return errors.New("too many redirects")
	}
	for _, header := range []string{"Authorization", "Cookie", "Referer"} {
		req.Header.Del(header)
	}
	return nil
}

func (f Fetcher) Ready() bool { return f.client != nil }

func (f Fetcher) Get(ctx context.Context, rawURL string, limit int64) (Fetched, error) {
	target, err := url.Parse(rawURL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return Fetched{}, errors.New("fetch: not an http or https URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return Fetched{}, fmt.Errorf("fetch from %s: the request could not be built", target.Host)
	}
	if f.userAgent != "" {
		req.Header.Set("User-Agent", f.userAgent)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		if blocked, ok := errors.AsType[*BlockedAddressError](err); ok {
			return Fetched{}, fmt.Errorf("fetch from %s: %w", target.Host, blocked)
		}
		return Fetched{}, fmt.Errorf("fetch from %s: the request failed", target.Host)
	}
	defer func() { _ = resp.Body.Close() }()
	if location := resp.Header.Get("Location"); strings.HasPrefix(location, magnetScheme+":") {
		return Fetched{Magnet: location}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return Fetched{}, fmt.Errorf("fetch from %s: status %d", target.Host, resp.StatusCode)
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	switch {
	case err != nil:
		return Fetched{}, fmt.Errorf("fetch from %s: the response was cut short", target.Host)
	case int64(len(content)) > limit:
		return Fetched{}, fmt.Errorf("fetch from %s: the file exceeds %d bytes", target.Host, limit)
	case len(content) == 0:
		return Fetched{}, fmt.Errorf("fetch from %s: the file is empty", target.Host)
	}
	return Fetched{Name: suggestedName(resp.Header.Get("Content-Disposition"), target), Content: content}, nil
}

func suggestedName(disposition string, target *url.URL) string {
	name := ""
	if _, params, err := mime.ParseMediaType(disposition); err == nil {
		name = params["filename"]
	}
	if name == "" {
		name = target.Path
	}
	name = path.Base(strings.ReplaceAll(name, `\`, "/"))
	if name == "." || name == "/" || name == ".." {
		return "download"
	}
	return name
}
