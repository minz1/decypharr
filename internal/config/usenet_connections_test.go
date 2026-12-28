package config_test

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
)

func loadConfig(t *testing.T, body string, env map[string]string) (*config.Config, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.Load(dir, config.MapEnv(env))
}

func TestRetiredUsenetMaxConnectionsStillLoads(t *testing.T) {
	t.Parallel()
	provider := map[string]string{
		"DECYPHARR_DOWNLOAD_FOLDER":                       "/downloads",
		"DECYPHARR_USENET__PROVIDERS__0__HOST":            "news.example.com",
		"DECYPHARR_USENET__PROVIDERS__0__USERNAME":        "user",
		"DECYPHARR_USENET__PROVIDERS__0__PASSWORD":        "pass",
		"DECYPHARR_USENET__PROVIDERS__0__MAX_CONNECTIONS": "40",
	}
	for _, tc := range []struct {
		name string
		body string
		env  map[string]string
		want int
	}{
		{name: "unset", body: `{}`, want: 0},
		{name: "file", body: `{"usenet":{"max_connections":7}}`, want: 7},
		{name: "environment", body: `{}`, env: map[string]string{"DECYPHARR_USENET__MAX_CONNECTIONS": "7"}, want: 7},
		{
			name: "both",
			body: `{"usenet":{"max_connections":30}}`,
			env:  map[string]string{"DECYPHARR_USENET__MAX_CONNECTIONS": "7"},
			want: 7,
		},
		{
			name: "not a number",
			body: `{}`,
			env:  map[string]string{"DECYPHARR_USENET__MAX_CONNECTIONS": "many"},
			want: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := maps.Clone(provider)
			maps.Copy(env, tc.env)
			c, err := loadConfig(t, tc.body, env)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if validateErr := c.Validate(); validateErr != nil {
				t.Fatalf("Validate: %v", validateErr)
			}
			if got := c.Usenet.MaxConnections; got != tc.want {
				t.Errorf("max_connections = %d, want %d", got, tc.want)
			}
			if got := c.Usenet.ProcessingMaxConnections; got != config.DefaultProcessingMaxConnections {
				t.Errorf("processing_max_connections = %d, want the default", got)
			}
			if got := c.Usenet.Providers[0].MaxConnections; got != 40 {
				t.Errorf("provider max_connections = %d, want 40", got)
			}
		})
	}
}

func TestRetiredUsenetMaxConnectionsHasNoEffect(t *testing.T) {
	t.Parallel()
	before, after := &config.Config{}, &config.Config{Usenet: config.Usenet{MaxConnections: 15}}
	if before.RequiresRestart(after) {
		t.Error("changing usenet.max_connections requires a restart")
	}
	if !after.Usenet.IsZero() {
		t.Error("usenet.max_connections alone counts as a usenet configuration")
	}
}
