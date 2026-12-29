package meta

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestGCOrphans(t *testing.T) {
	t.Parallel()
	now := time.Unix(1800000000, 0)
	const minAge = time.Hour
	dir := t.TempDir()
	store := openStore(t, dir)
	ages := map[string]time.Duration{
		"referenced.meta":       48 * time.Hour,
		"stale.meta":            2 * time.Hour,
		"boundary.meta":         minAge,
		"young.meta":            minAge - time.Second,
		"future.meta":           -time.Minute,
		".tmp-123.partial":      2 * time.Hour,
		".tmp-456.partial":      time.Second,
		"legacy.meta.tmp":       2 * time.Hour,
		"unrelated.txt":         48 * time.Hour,
		".codec-v2.done":        48 * time.Hour,
		"referenced-too.meta":   48 * time.Hour,
		"directory.meta/nested": 48 * time.Hour,
	}
	for name, age := range ages {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	keep := map[string]bool{"referenced": true, "referenced-too": true, "stale": false}

	removed, err := store.GCOrphans(t.Context(), keep, minAge, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".tmp-123.partial", "boundary.meta", "legacy.meta.tmp", "stale.meta"}
	if slices.Sort(removed); !slices.Equal(removed, want) {
		t.Fatalf("removed %v, want %v", removed, want)
	}
	for name := range ages {
		_, statErr := os.Stat(filepath.Join(dir, name))
		if gone := os.IsNotExist(statErr); gone != slices.Contains(want, name) {
			t.Errorf("%s: gone = %v", name, gone)
		}
	}
}

func TestGCOrphansRefusesToGuess(t *testing.T) {
	t.Parallel()
	now := time.Unix(1800000000, 0)
	dir := t.TempDir()
	store := openStore(t, dir)
	path := filepath.Join(dir, "release.meta")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, collect := range map[string]func() ([]string, error){
		"unknown references": func() ([]string, error) {
			return store.GCOrphans(t.Context(), nil, time.Minute, now)
		},
		"no minimum age": func() ([]string, error) {
			return store.GCOrphans(t.Context(), map[string]bool{}, 0, now)
		},
		"cancelled": func() ([]string, error) {
			return store.GCOrphans(cancelled, map[string]bool{}, time.Minute, now)
		},
	} {
		if removed, err := collect(); err == nil || len(removed) != 0 {
			t.Errorf("%s: removed %v, %v", name, removed, err)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the manifest is gone: %v", err)
	}
}
