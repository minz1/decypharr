package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

const (
	defaultFetchTimeout = time.Minute
	maxRedirects        = 10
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

func NewFetcher(client *http.Client, userAgent string) Fetcher {
	if client == nil {
		client = &http.Client{Timeout: defaultFetchTimeout}
	}
	stopAtMagnet := *client
	stopAtMagnet.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if strings.EqualFold(req.URL.Scheme, magnetScheme) {
			return http.ErrUseLastResponse
		}
		if len(via) >= maxRedirects {
			return errors.New("too many redirects")
		}
		return nil
	}
	return Fetcher{client: &stopAtMagnet, userAgent: userAgent}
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
