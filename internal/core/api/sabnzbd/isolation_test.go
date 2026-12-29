package sabnzbd_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/apitest"
	"github.com/sirrobot01/decypharr/internal/core/api/sabnzbd"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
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

type scoped struct {
	client

	touched               *[]string
	mine, theirs, waiting string
}

func twoCategories(t *testing.T) scoped {
	t.Helper()
	touched := new([]string)
	c := newClient(t, func(config *sabnzbd.Config) { config.Commander = recording{config.Commander, touched} })
	out := scoped{client: c, touched: touched}
	out.mine, out.theirs, out.waiting = c.add(t, "tv"), c.add(t, "books"), c.add(t, "books")
	c.rig.FailNZB(t, out.mine, outcome.ReleaseVerdict{}, "x")
	c.rig.FailNZB(t, out.theirs, outcome.ReleaseVerdict{}, "x")
	return out
}

func (c scoped) asSonarr(t *testing.T, query string) (int, string) {
	t.Helper()
	auth := "&ma_username=" + url.QueryEscape(apitest.SonarrHost) + "&ma_password=" + apitest.SonarrKey
	got := apitest.Do(t, c.handler, apitest.Request{Target: "/api?" + query + auth})
	return got.Code, got.Body.String()
}

func TestAnArrSeesOnlyItsOwnCategory(t *testing.T) {
	t.Parallel()
	c := twoCategories(t)
	for _, query := range []string{"mode=queue", "mode=queue&nzo_ids=" + c.waiting} {
		if code, body := c.asSonarr(t, query); code != http.StatusOK || strings.Contains(body, c.waiting) {
			t.Errorf("%s: %d %s", query, code, body)
		}
	}
	for _, query := range []string{"mode=history", "mode=history&nzo_ids=" + c.theirs + "," + c.mine} {
		if _, body := c.asSonarr(t, query); strings.Contains(body, c.theirs) || !strings.Contains(body, c.mine) {
			t.Errorf("%s: %s", query, body)
		}
	}
	if _, body := c.asSonarr(t, "mode=get_cats"); body != `{"categories":["*","tv"]}`+"\n" {
		t.Errorf("get_cats %s", body)
	}
	_, config := c.asSonarr(t, "mode=get_config")
	if strings.Contains(config, "books") || !strings.Contains(config, `"name":"tv"`) {
		t.Errorf("get_config %s", config)
	}
	for _, query := range []string{"mode=queue&cat=books", "mode=history&cat=books"} {
		if code, body := c.asSonarr(t, query); code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s", query, code, body)
		}
	}
}

func TestAnArrChangesOnlyItsOwnCategory(t *testing.T) {
	t.Parallel()
	c := twoCategories(t)
	for _, query := range []string{
		"mode=history&name=delete&value=" + c.theirs, "mode=queue&name=delete&value=" + c.waiting,
		"mode=history&name=delete&value=failed",
		"mode=queue&name=pause&value=" + c.waiting, "mode=queue&name=resume&value=" + c.waiting,
	} {
		if code, body := c.asSonarr(t, query); code != http.StatusOK {
			t.Errorf("%s: %d %s", query, code, body)
		}
	}
	if _, body := c.asSonarr(t, "mode=retry&value="+c.theirs); !strings.Contains(body, `"status":false`) {
		t.Errorf("retry of another category: %s", body)
	}
	if len(*c.touched) != 0 {
		t.Errorf("commands reached %q", *c.touched)
	}
	for id, want := range map[string]grab.Phase{
		c.mine: grab.PhaseDeleting, c.theirs: grab.PhaseFailed, c.waiting: grab.PhaseQueued,
	} {
		if phase := c.rig.Snapshot(t, id).State.Phase; phase != want {
			t.Errorf("%s is %s, want %s", id, phase, want)
		}
	}
}
