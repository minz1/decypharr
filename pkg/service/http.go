package service

import (
	"crypto/tls"
	"net"
	"net/http"
	"time"

	"github.com/sirrobot01/decypharr/internal/bandwidth"
)

const (
	streamDialTimeout         = 5 * time.Second
	streamKeepAlive           = 30 * time.Second
	streamTLSSessionCacheSize = 200
	streamTLSHandshakeTimeout = 20 * time.Second
	streamMaxIdleConns        = 1000
	streamMaxConnsPerHost     = 500
	streamAnswerTimeout       = 30 * time.Second
	streamIdleConnTimeout     = 120 * time.Second
	streamMaxHeaderBytes      = 1 << 20
	streamWriteBufferSize     = 32 << 10
	streamReadBufferSize      = 256 << 10
)

func streamingClient(base *tls.Config, limiter *bandwidth.Limiter) *http.Client {
	return &http.Client{Transport: limiter.Transport(streamingTransport(base))}
}

func streamingTransport(base *tls.Config) *http.Transport {
	dialer := &net.Dialer{Timeout: streamDialTimeout, KeepAlive: streamKeepAlive}
	streamTLS := base.Clone()
	streamTLS.ClientSessionCache = tls.NewLRUClientSessionCache(streamTLSSessionCacheSize)
	return &http.Transport{
		TLSClientConfig: streamTLS, TLSHandshakeTimeout: streamTLSHandshakeTimeout, MaxIdleConns: streamMaxIdleConns,
		MaxIdleConnsPerHost: streamMaxConnsPerHost, MaxConnsPerHost: streamMaxConnsPerHost,
		IdleConnTimeout: streamIdleConnTimeout, DialContext: dialer.DialContext, Proxy: http.ProxyFromEnvironment,
		MaxResponseHeaderBytes: streamMaxHeaderBytes, WriteBufferSize: streamWriteBufferSize,
		ReadBufferSize: streamReadBufferSize, ResponseHeaderTimeout: streamAnswerTimeout,
	}
}
