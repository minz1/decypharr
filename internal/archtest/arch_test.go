package archtest_test

import (
	"slices"
	"strings"
	"testing"
)

type guard func(tree) []string

func guards() map[string]guard {
	return map[string]guard{
		"appendstore":         appendstoreGuard,
		"goroutines":          goroutineGuard,
		"contexts":            contextGuard,
		"keyed asks":          keyedAskGuard,
		"provider deletes":    providerDeleteGuard,
		"lint skips":          lintSkipGuard,
		"tls verification":    tlsGuard,
		"sleeps":              sleepGuard,
		"test sleeps":         testSleepGuard,
		"std log":             stdLogGuard,
		"default http client": httpDefaultGuard,
		"nntp answers":        answerGuard,
		"test names":          testNameGuard,
		"generated code":      codegenGuard,
		"dependencies":        dependencyGuard,
		"built assets":        builtAssetGuard,
		"release files":       releaseFileGuard,
	}
}

func readsIndex(name string) bool { return name == "built assets" || name == "release files" }

func TestArchitecture(t *testing.T) {
	t.Parallel()
	clean := loadTree(t)
	for name, check := range guards() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if clean.tracked == nil && readsIndex(name) {
				t.Skip("not a git checkout")
			}
			for _, finding := range check(clean) {
				t.Error(finding)
			}
		})
	}
}

func TestGuardsFindPlantedViolations(t *testing.T) {
	t.Parallel()
	clean := loadTree(t)
	for name, p := range plants() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if clean.tracked == nil && readsIndex(p.guard) {
				t.Skip("not a git checkout")
			}
			check := guards()[p.guard]
			before := check(clean)
			found := slices.DeleteFunc(check(p.apply(t, clean)), func(finding string) bool {
				return slices.Contains(before, finding)
			})
			if len(found) != len(p.want) {
				t.Errorf("the guard %q found %q, want %d findings %q", p.guard, found, len(p.want), p.want)
			}
			for _, want := range p.want {
				if !slices.ContainsFunc(found, func(finding string) bool { return strings.Contains(finding, want) }) {
					t.Errorf("the guard %q found %q, want %q", p.guard, found, want)
				}
			}
		})
	}
}

func TestEveryGuardHasAPlant(t *testing.T) {
	t.Parallel()
	planted := map[string]bool{}
	for _, p := range plants() {
		planted[p.guard] = true
	}
	for name := range guards() {
		if !planted[name] {
			t.Errorf("the guard %q has no planted violation", name)
		}
	}
}

func TestAllowlistsReportDeadEntries(t *testing.T) {
	t.Parallel()
	for name, allowed := range allowlists() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			found := guards()[name](emptyTree())
			for key := range allowed {
				want := key + ": stale allowlist entry"
				if !slices.ContainsFunc(found, func(finding string) bool { return strings.HasPrefix(finding, want) }) {
					t.Errorf("the guard %q found %q, want %q", name, found, want)
				}
			}
		})
	}
}
