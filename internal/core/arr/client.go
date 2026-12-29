package arr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const (
	maxReplyBytes = 8 << 20
	drainBytes    = 64 << 10
	redacted      = "REDACTED"
)

type Doer interface {
	Do(request *http.Request) (*http.Response, error)
}

type onceDoer interface {
	DoOnce(request *http.Request) (*http.Response, error)
}

type NoRedirectDoer interface {
	Doer
	DoNoRedirect(request *http.Request) (*http.Response, error)
}

type Config struct {
	Name   string
	Type   profile.ArrType
	Host   string
	APIKey string
	HTTP   Doer
	Logger zerolog.Logger
}

type Client struct {
	name   string
	kind   profile.ArrType
	base   *url.URL
	apiKey string
	http   Doer
	log    zerolog.Logger
}

type call struct {
	method  string
	path    []string
	query   url.Values
	payload any
}

func NewClient(config Config) (*Client, error) {
	var problems []error
	require := func(ok bool, problem string) {
		if !ok {
			problems = append(problems, errors.New(problem))
		}
	}
	base, err := url.Parse(config.Host)
	valid := err == nil && base.Hostname() != "" && (base.Scheme == "http" || base.Scheme == "https")
	require(valid, "the host is not an absolute http or https URL")
	require(!valid || base.User == nil && base.RawQuery == "" && base.Fragment == "",
		"the host carries credentials, a query or a fragment")
	require(config.Name != "", "no name")
	require(config.APIKey != "", "no API key")
	var doer Doer
	if isNil(config.HTTP) {
		require(false, "no HTTP client")
	} else {
		safe, ok := withoutRedirects(config.HTTP)
		require(ok, "the HTTP client may follow redirects")
		doer = safe
	}
	if err = errors.Join(problems...); err != nil {
		return nil, fmt.Errorf("arr %q: %w", config.Name, err)
	}
	return &Client{
		name: config.Name, kind: config.Type, base: base, apiKey: config.APIKey,
		http: doer, log: config.Logger.With().Str("arr", config.Name).Logger(),
	}, nil
}

func isNil(value any) bool {
	reflected := reflect.ValueOf(value)
	nillable := []reflect.Kind{reflect.Pointer, reflect.Func, reflect.Map, reflect.Interface}
	return !reflected.IsValid() || slices.Contains(nillable, reflected.Kind()) && reflected.IsNil()
}

func withoutRedirects(doer Doer) (Doer, bool) {
	switch client := doer.(type) {
	case *http.Client:
		clone := *client
		clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		return &clone, true
	case NoRedirectDoer:
		return client, true
	}
	return nil, false
}

func (c *Client) api(parts ...string) []string {
	version := "v3"
	if c.kind == profile.ArrLidarr || c.kind == profile.ArrReadarr {
		version = "v1"
	}
	return append([]string{"api", version}, parts...)
}

func (c *Client) read(ctx context.Context, path []string, query url.Values, out any) DeliveryResult {
	return c.roundTrip(ctx, call{method: http.MethodGet, path: path, query: query}, out)
}

func (c *Client) write(ctx context.Context, method string, path []string, payload any) DeliveryResult {
	return c.roundTrip(ctx, call{method: method, path: path, payload: payload}, nil)
}

func (c *Client) roundTrip(ctx context.Context, sent call, out any) DeliveryResult {
	what := sent.method + " " + strings.Join(sent.path, "/")
	request, err := c.build(ctx, sent)
	if err != nil {
		return permanent(what + ": " + c.scrub(err))
	}
	response, err := c.send(request)
	if err != nil {
		return retryable(what + ": " + c.scrub(err))
	}
	defer func() { _ = response.Body.Close() }()
	if response.Request != nil && response.Request.Response != nil {
		return retryable(what + ": the request was redirected")
	}
	result := DeliveryResult{
		Kind:   classify(response.StatusCode),
		Status: response.StatusCode,
		Reason: fmt.Sprintf("%s: HTTP %d", what, response.StatusCode),
	}
	if result.Kind != Delivered || out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, drainBytes))
		return result
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxReplyBytes+1))
	switch {
	case err != nil:
		return retryable(what + ": " + c.scrub(err))
	case len(body) > maxReplyBytes:
		return retryable(what + ": the reply is too large")
	}
	if err = json.Unmarshal(body, out); err != nil {
		return retryable(what + ": unreadable reply")
	}
	return result
}

func (c *Client) build(ctx context.Context, sent call) (*http.Request, error) {
	target := *c.base
	target.Path = strings.TrimSuffix(target.Path, "/") + "/" + strings.Join(sent.path, "/")
	target.RawPath = ""
	target.RawQuery = sent.query.Encode()
	var body io.Reader
	if sent.payload != nil {
		encoded, err := json.Marshal(sent.payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, sent.method, target.String(), body)
	if err != nil {
		return nil, err
	}
	request.GetBody = nil
	request.Header.Set("X-Api-Key", c.apiKey)
	request.Header.Set("Accept", "application/json")
	if sent.payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return request, nil
}

func (c *Client) send(request *http.Request) (*http.Response, error) {
	if single, ok := c.http.(onceDoer); ok && request.Method != http.MethodGet {
		return single.DoOnce(request)
	}
	if direct, ok := c.http.(NoRedirectDoer); ok {
		return direct.DoNoRedirect(request)
	}
	return c.http.Do(request)
}

func (c *Client) scrub(err error) string {
	if located, ok := errors.AsType[*url.Error](err); ok {
		err = located.Err
	}
	return strings.ReplaceAll(err.Error(), c.apiKey, redacted)
}
