package archtest_test

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// builtAssetGuard keeps the built UI out of git. The placeholder stays tracked and empty because go:embed needs a
// file there on a fresh checkout; a staged change or deletion of it is the mistake this catches.
func builtAssetGuard(t tree) []string {
	const placeholder = assetDir + ".placeholder"
	var out []string
	if t.tracked[placeholder] != digest(nil) {
		out = append(out, placeholder+": must stay tracked and empty; unstage the change")
	}
	for _, name := range slices.Sorted(maps.Keys(t.tracked)) {
		if strings.HasPrefix(name, assetDir) && name != placeholder {
			out = append(out, name+": the built UI stays out of git")
		}
	}
	return out
}

func releaseFileGuard(t tree) []string {
	var hits []hit
	var out []string
	pinned := syntheticNZBs()
	for _, name := range slices.Sorted(maps.Keys(t.tracked)) {
		if !isNZB(name) {
			continue
		}
		hits = append(hits, hit{name, name + ": tracked NZB; indexer NZBs never go into the public repo"})
		if want, listed := pinned[name]; listed && t.tracked[name] != want {
			out = append(out, name+": differs from its pinned synthetic content")
		}
	}
	return append(out, beyond(hits, releaseFiles())...)
}

func goRequires(mod string) []string {
	var out []string
	block := false
	for line := range strings.Lines(mod) {
		code, comment, _ := strings.Cut(line, "//")
		fields := strings.Fields(code)
		note := strings.TrimSpace(comment)
		switch {
		case len(fields) == 0 || note == "indirect" || strings.HasPrefix(note, "indirect;"):
		case fields[0] == ")":
			block = false
		case block:
			out = append(out, fields[0])
		case fields[0] != "require" || len(fields) == 1:
		case fields[1] == "(":
			block = true
		default:
			out = append(out, fields[1])
		}
	}
	return out
}

func npmRequires(manifest string) ([]string, error) {
	var pkg struct {
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
	}
	if err := json.Unmarshal([]byte(manifest), &pkg); err != nil {
		return nil, err
	}
	var out []string
	for _, deps := range []map[string]string{
		pkg.Dependencies, pkg.DevDependencies, pkg.OptionalDependencies, pkg.PeerDependencies,
	} {
		out = append(out, slices.Sorted(maps.Keys(deps))...)
	}
	return out, nil
}

func dependencyGuard(t tree) []string {
	var hits []hit
	var out []string
	for _, name := range goRequires(t.manifests["go.mod"]) {
		hits = append(hits, hit{name, "go.mod: new direct dependency " + name})
	}
	npm, err := npmRequires(t.manifests["package.json"])
	if err != nil {
		out = append(out, "package.json: "+err.Error())
	}
	for _, name := range npm {
		hits = append(hits, hit{name, "package.json: new dependency " + name})
	}
	return append(out, beyond(hits, dependencies())...)
}
