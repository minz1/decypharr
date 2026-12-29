package config

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestPruneDefaults(t *testing.T) {
	t.Parallel()
	c := &Config{}
	c.applyPruneDefaults()
	p := c.Prune
	if p.Mode != PruneModeReport || p.Interval != "1h" || p.Grace != "168h" {
		t.Fatalf("defaults wrong: %+v", p)
	}
	if p.Enabled || p.Roots != nil {
		t.Fatalf("enabled/roots must stay zero: %+v", p)
	}
}

func TestPruneValidate(t *testing.T) {
	t.Parallel()
	valid := func() Prune {
		p := Prune{Enabled: true, Roots: []string{"/data/library", "/data/downloads"}}
		c := &Config{Prune: p}
		c.applyPruneDefaults()
		return c.Prune
	}
	tests := []struct {
		name    string
		mutate  func(p *Prune)
		strm    bool
		wantErr bool
	}{
		{"valid", func(*Prune) {}, false, false},
		{"no roots", func(p *Prune) { p.Roots = nil }, false, true},
		{"relative root", func(p *Prune) { p.Roots = []string{"data/library"} }, false, true},
		{"bad mode", func(p *Prune) { p.Mode = "purge" }, false, true},
		{"bad grace", func(p *Prune) { p.Grace = "soon" }, false, true},
		{"bad interval", func(p *Prune) { p.Interval = "bogus" }, false, true},
		{"zero grace", func(p *Prune) { p.Grace = "0s" }, false, true},
		{"negative grace", func(p *Prune) { p.Grace = "-5h" }, false, true},
		{"short grace", func(p *Prune) { p.Grace = "59m" }, false, true},
		{"min grace", func(p *Prune) { p.Interval = "30m"; p.Grace = "1h" }, false, false},
		{"grace equals interval", func(p *Prune) { p.Interval = "1h"; p.Grace = "1h" }, false, true},
		{"grace twice interval", func(p *Prune) { p.Interval = "1h"; p.Grace = "2h" }, false, false},
		{"grace week interval hour", func(p *Prune) { p.Interval = "1h"; p.Grace = "168h" }, false, false},
		{"zero interval", func(p *Prune) { p.Interval = "0s" }, false, true},
		{"negative interval", func(p *Prune) { p.Interval = "-1h" }, false, true},
		{"schedule over a day", func(p *Prune) { p.Interval = "25h" }, false, true},
		{"schedule of a day", func(p *Prune) { p.Interval = "24h" }, false, false},
		{"clock interval", func(p *Prune) { p.Interval = "03:00" }, false, true},
		{"cron interval", func(p *Prune) { p.Interval = "0 3 * * *" }, false, true},
		{"root slash", func(p *Prune) { p.Roots = []string{"/"} }, false, true},
		{"root dotdot", func(p *Prune) { p.Roots = []string{"/data/../etc"} }, false, true},
		{"root trailing slash", func(p *Prune) { p.Roots = []string{"/data/library/"} }, false, true},
		{"strm enabled", func(*Prune) {}, true, true},
		{"disabled no roots", func(p *Prune) { p.Enabled = false; p.Roots = nil }, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := valid()
			tt.mutate(&p)
			err := p.validate(tt.strm)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestPruneGraceDuration(t *testing.T) {
	t.Parallel()
	if got := (Prune{Grace: "168h"}).GraceDuration().Hours(); got != 168 {
		t.Fatalf("grace = %v", got)
	}
}

func TestPruneJSONRoundTrip(t *testing.T) {
	t.Parallel()
	in := []byte(`{"enabled":true,"mode":"delete","interval":"1h","grace":"168h",` +
		`"roots":["/data/library","/data/downloads"]}`)
	var c Config
	if err := json.Unmarshal([]byte(`{"prune":`+string(in)+`}`), &c); err != nil {
		t.Fatal(err)
	}
	c.setDefaults()
	out, err := json.Marshal(c.Prune)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, in) {
		t.Fatalf("section changed:\n got %s\nwant %s", out, in)
	}
}

func TestPruneCheckLoadable(t *testing.T) {
	t.Parallel()
	bad := &Config{Prune: Prune{Enabled: true, Roots: []string{"data/library"}}}
	bad.applyPruneDefaults()
	if err := bad.CheckLoadable(); err == nil {
		t.Fatal("enabled prune with a relative root must fail CheckLoadable")
	}
	off := &Config{Prune: Prune{Mode: "purge", Grace: "soon", Roots: []string{"x"}}}
	if err := off.CheckLoadable(); err != nil {
		t.Fatalf("disabled prune must not block loading: %v", err)
	}
}
