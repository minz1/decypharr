package qbit_test

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/apitest"
	"github.com/sirrobot01/decypharr/internal/core/api/qbit"
	"github.com/sirrobot01/decypharr/internal/core/grab"
)

type recording struct {
	api.Commander

	touched *[]string
}

func (r recording) Pause(_ context.Context, grabID string) error {
	*r.touched = append(*r.touched, grabID)
	return nil
}

func (r recording) Resume(ctx context.Context, grabID string) error { return r.Pause(ctx, grabID) }

func (r recording) Recheck(ctx context.Context, grabID string) error { return r.Pause(ctx, grabID) }

type scoped struct {
	client

	touched *[]string
}

func twoCategories(t *testing.T) scoped {
	t.Helper()
	touched := new([]string)
	c := newClient(t, func(config *qbit.Config) { config.Commander = recording{config.Commander, touched} })
	c.add(t, "tv", magnet(apitest.Hash))
	c.add(t, "books", magnet(otherHash))
	return scoped{client: c, touched: touched}
}

func (c scoped) asSonarr(t *testing.T, target string, form url.Values) (int, string) {
	t.Helper()
	method := http.MethodGet
	if form != nil {
		method = http.MethodPost
	}
	got := c.do(t, apitest.Request{
		Method: method, Target: target, Header: basic(apitest.SonarrHost, apitest.SonarrKey), Form: form,
	})
	return got.Code, got.Body.String()
}

func TestAnArrSeesOnlyItsOwnCategory(t *testing.T) {
	t.Parallel()
	c := twoCategories(t)
	for _, target := range []string{"torrents/info", "torrents/info?hashes=" + otherHash + "|" + apitest.Hash} {
		code, body := c.asSonarr(t, target, nil)
		if code != http.StatusOK || strings.Contains(body, otherHash) || !strings.Contains(body, apitest.Hash) {
			t.Errorf("%s: %d %s", target, code, body)
		}
	}
	_, categories := c.asSonarr(t, "torrents/categories", nil)
	if strings.Contains(categories, "books") || !strings.Contains(categories, "tv") {
		t.Errorf("categories %s", categories)
	}
	for _, target := range []string{"torrents/properties?hash=", "torrents/files?hash="} {
		for _, name := range []string{otherHash, "grab-2"} {
			if code, body := c.asSonarr(t, target+name, nil); code != http.StatusNotFound {
				t.Errorf("%s%s: %d %s", target, name, code, body)
			}
		}
	}
}

func TestAnArrChangesOnlyItsOwnCategory(t *testing.T) {
	t.Parallel()
	c := twoCategories(t)
	both := url.Values{"hashes": {otherHash + "|" + apitest.Hash}}
	for _, target := range []string{"torrents/pause", "torrents/resume", "torrents/recheck"} {
		if code, body := c.asSonarr(t, target, both); code != http.StatusOK {
			t.Errorf("%s: %d %s", target, code, body)
		}
	}
	if !slices.Equal(*c.touched, []string{"grab-1", "grab-1", "grab-1"}) {
		t.Errorf("commands reached %q", *c.touched)
	}
	moved := url.Values{"hashes": {otherHash}, "category": {"tv"}}
	if code, _ := c.asSonarr(t, "torrents/setCategory", moved); code != http.StatusOK {
		t.Errorf("set category of a hidden torrent: %d", code)
	}
	elsewhere := url.Values{"urls": {magnet(otherHash)}, "category": {"books"}}
	for _, target := range []string{"torrents/add", "torrents/createCategory"} {
		if code, body := c.asSonarr(t, target, elsewhere); code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s", target, code, body)
		}
	}
	code, body := c.asSonarr(t, "torrents/add", url.Values{"urls": {magnet(otherHash)}, "category": {"tv"}})
	if code != http.StatusConflict || strings.Contains(body, "books") {
		t.Errorf("adding another category's torrent: %d %s", code, body)
	}
	hidden := url.Values{"hashes": {otherHash + "|grab-2"}}
	if code, _ = c.asSonarr(t, "torrents/delete", hidden); code != http.StatusOK {
		t.Errorf("delete: %d", code)
	}
	if phase := c.rig.Snapshot(t, "grab-2").State.Phase; phase != grab.PhaseQueued {
		t.Errorf("another category's torrent is %s", phase)
	}
}
