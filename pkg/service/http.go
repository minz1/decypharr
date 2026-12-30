package service

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/bandwidth"
	"github.com/sirrobot01/decypharr/internal/request"
)

const (
	// The stream transport's own timeouts sit inside the library session's
	// per-attempt open budget (20s, see pkg/library), so a dead edge fails an
	// attempt with the transport's specific error (TLS handshake timeout,
	// timeout awaiting response headers) before the session's watchdog has to
	// cut it, and the session still has room to retry and rotate the link
	// within the FUSE read deadline.
	streamDialTimeout         = 5 * time.Second
	streamKeepAlive           = 30 * time.Second
	streamTLSSessionCacheSize = 200
	streamTLSHandshakeTimeout = 10 * time.Second
	streamMaxIdleConns        = 1000
	streamMaxConnsPerHost     = 500
	streamAnswerTimeout       = 15 * time.Second
	streamIdleConnTimeout     = 120 * time.Second
	streamMaxHeaderBytes      = 1 << 20
	streamWriteBufferSize     = 32 << 10
	streamReadBufferSize      = 256 << 10

	// The speed test is not bound by the FUSE read deadline, so it keeps the
	// transport timeouts it always had instead of the tighter streaming ones.
	speedTestTLSHandshakeTimeout = 20 * time.Second
	speedTestAnswerTimeout       = 30 * time.Second
	speedTestDownloadTimeout     = 60 * time.Second
	maxSpeedTestRedirects        = 5
	speedTestMaxIdlePerHost      = 4
)

func streamingClient(base *tls.Config, limiter *bandwidth.Limiter) *http.Client {
	return &http.Client{Transport: limiter.Transport(streamingTransport(base))}
}

func streamingTransport(base *tls.Config) *http.Transport {
	dialer := &net.Dialer{Timeout: streamDialTimeout, KeepAlive: streamKeepAlive}
	var streamTLS *tls.Config
	if base != nil {
		streamTLS = base.Clone()
	} else {
		streamTLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	streamTLS.ClientSessionCache = tls.NewLRUClientSessionCache(streamTLSSessionCacheSize)
	return &http.Transport{
		TLSClientConfig: streamTLS, TLSHandshakeTimeout: streamTLSHandshakeTimeout, MaxIdleConns: streamMaxIdleConns,
		MaxIdleConnsPerHost: streamMaxConnsPerHost, MaxConnsPerHost: streamMaxConnsPerHost,
		IdleConnTimeout: streamIdleConnTimeout, DialContext: dialer.DialContext, Proxy: http.ProxyFromEnvironment,
		MaxResponseHeaderBytes: streamMaxHeaderBytes, WriteBufferSize: streamWriteBufferSize,
		ReadBufferSize: streamReadBufferSize, ResponseHeaderTimeout: streamAnswerTimeout,
	}
}

func speedTestDownloadClient(base *tls.Config, limiter *bandwidth.Limiter, proxyURL string) *http.Client {
	dialer := &net.Dialer{Timeout: streamDialTimeout, KeepAlive: streamKeepAlive}
	var clientTLS *tls.Config
	if base != nil {
		clientTLS = base.Clone()
	} else {
		clientTLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	transport := &http.Transport{
		TLSClientConfig:        clientTLS,
		TLSHandshakeTimeout:    speedTestTLSHandshakeTimeout,
		MaxIdleConnsPerHost:    speedTestMaxIdlePerHost,
		IdleConnTimeout:        streamIdleConnTimeout,
		DialContext:            dialer.DialContext,
		MaxResponseHeaderBytes: streamMaxHeaderBytes,
		ResponseHeaderTimeout:  speedTestAnswerTimeout,
		ForceAttemptHTTP2:      true,
	}
	switch {
	case strings.TrimSpace(proxyURL) != "":
		request.SetProxy(transport, proxyURL)
	case hasEnvProxy():
		transport.Proxy = http.ProxyFromEnvironment
	default:
		transport.DialContext = speedTestPublicDial(dialer)
	}
	var rt http.RoundTripper = transport
	if limiter != nil {
		rt = limiter.Transport(transport)
	}
	return &http.Client{
		Transport:     rt,
		Timeout:       speedTestDownloadTimeout,
		CheckRedirect: speedTestCheckRedirect,
	}
}

func hasEnvProxy() bool {
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

func speedTestPublicDial(dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		addresses, err := resolveAddresses(ctx, host)
		if err != nil {
			return nil, err
		}
		locals, err := localInterfaceAddrs()
		if err != nil {
			return nil, fmt.Errorf("read local addresses: %w", err)
		}
		for _, candidate := range addresses {
			if !isPublicAddr(candidate) || slices.Contains(locals, candidate) {
				return nil, errors.New("speed test target address is not public")
			}
		}
		var failures []error
		for _, candidate := range addresses {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(candidate.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			failures = append(failures, dialErr)
		}
		return nil, errors.Join(failures...)
	}
}

func resolveAddresses(ctx context.Context, host string) ([]netip.Addr, error) {
	var found []netip.Addr
	if literal, err := netip.ParseAddr(host); err == nil {
		found = append(found, literal)
	} else if found, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host); err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, errors.New("host has no address")
	}
	out := make([]netip.Addr, 0, len(found))
	for _, address := range found {
		out = append(out, address.Unmap())
	}
	return out, nil
}

func localInterfaceAddrs() ([]netip.Addr, error) {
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

func isPublicAddr(address netip.Addr) bool {
	address = address.Unmap()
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

func isBlockedSpeedTestHost(host string) bool {
	trimmed := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if trimmed == "" || trimmed == "localhost" || strings.HasSuffix(trimmed, ".localhost") {
		return true
	}
	if ip, err := netip.ParseAddr(trimmed); err == nil {
		return !isPublicAddr(ip)
	}
	return false
}

func speedTestCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxSpeedTestRedirects {
		return errors.New("too many redirects")
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return errors.New("redirected to a scheme other than http or https")
	}
	if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && scheme != "https" {
		return errors.New("redirected from https to http")
	}
	if isBlockedSpeedTestHost(req.URL.Hostname()) {
		return errors.New("redirected to a non-public host")
	}
	for _, header := range []string{"Authorization", "Cookie", "Referer"} {
		req.Header.Del(header)
	}
	return nil
}
