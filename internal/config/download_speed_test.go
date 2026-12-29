package config_test

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
)

func TestMaxDownloadSpeed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		value string
		want  int64
		fails bool
	}{
		{name: "unset", value: "", want: 0},
		{name: "blank", value: "  ", want: 0},
		{name: "zero", value: "0", want: 0},
		{name: "size", value: "10MB", want: 10 << 20},
		{name: "fraction", value: "1.5M", want: 3 << 19},
		{name: "text", value: "fast", fails: true},
		{name: "negative", value: "-1MB", fails: true},
		{name: "negative half a byte", value: "-0.5", fails: true},
		{name: "negative tenth of a byte", value: " -0.1", fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &config.Config{MaxDownloadSpeed: tc.value}
			if err := c.CheckLoadable(); (err != nil) != tc.fails {
				t.Fatalf("CheckLoadable(%q) = %v, want failure %v", tc.value, err, tc.fails)
			}
			if got := c.GetMaxDownloadSpeed(); got != tc.want {
				t.Fatalf("GetMaxDownloadSpeed(%q) = %d, want %d", tc.value, got, tc.want)
			}
		})
	}
}

func TestMaxDownloadSpeedLoadsFromFileAndEnvironment(t *testing.T) {
	t.Parallel()
	c, err := loadConfig(t, `{"max_download_speed":"10MB"}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.GetMaxDownloadSpeed(); got != 10<<20 {
		t.Fatalf("speed from the file = %d, want 10MB", got)
	}
	c, err = loadConfig(t, `{"max_download_speed":"10MB"}`, map[string]string{"DECYPHARR_MAX_DOWNLOAD_SPEED": "2MB"})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.GetMaxDownloadSpeed(); got != 2<<20 {
		t.Fatalf("speed from the environment = %d, want 2MB", got)
	}
}

func TestMaxDownloadSpeedNeedsNoRestart(t *testing.T) {
	t.Parallel()
	before, after := &config.Config{}, &config.Config{MaxDownloadSpeed: "10MB"}
	if before.RequiresRestart(after) {
		t.Fatal("changing the download speed cap requires a restart")
	}
}
