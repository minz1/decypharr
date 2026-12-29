package archtest_test

import (
	"fmt"
	"maps"
	"strings"
	"testing"
)

// plant is a violation laid over the repo tree. files are added or replaced; manifest has old replaced by new, or
// new appended when old is empty; tracked joins the file inventory; sleeps joins the production sleep allowlist. want
// names the findings the plant adds, all of them, so a fixture that must stay exempt is proven by their number.
type plant struct {
	guard    string
	files    map[string]string
	manifest string
	old      string
	new      string
	tracked  map[string]string
	sleeps   map[string]int
	want     []string
}

func (p plant) apply(tb testing.TB, clean tree) tree {
	tb.Helper()
	planted := clean.clone()
	for name, src := range p.files {
		if err := planted.parse(name, src); err != nil {
			tb.Fatal(err)
		}
	}
	switch {
	case p.manifest == "":
	case p.old == "":
		planted.manifests[p.manifest] += p.new
	default:
		planted.manifests[p.manifest] = strings.Replace(planted.manifests[p.manifest], p.old, p.new, 1)
	}
	maps.Copy(planted.tracked, p.tracked)
	maps.Copy(planted.sleeps, p.sleeps)
	return planted
}

func plants() map[string]plant {
	out := map[string]plant{}
	maps.Copy(out, concurrencyPlants())
	maps.Copy(out, codePlants())
	maps.Copy(out, sleepPlants())
	maps.Copy(out, bubblePlants())
	maps.Copy(out, repoPlants())
	maps.Copy(out, verdictPlants())
	maps.Copy(out, corePlants())
	return out
}

func concurrencyFixtures() map[string]string {
	const exempt = "\n\nfunc f() { go work(); _ = context.Background() }\n"
	const imports = "\n\nimport \"context\"" + exempt
	return map[string]string{
		"pkg/a/a.go": `package a

import "context"

func start() {
	go work()
	_ = context.Background()
}

type owner struct{ r runner }

func (o owner) Handle(ctx context.Context, key string, st *int, m int, fx *keyed.Effects[string, int]) {
	fx.Go("child", func(ctx context.Context) int { return o.lookup(ctx) }, nil)
}

func (o owner) lookup(ctx context.Context) int {
	v, _ := o.r.Ask(ctx, "k", 1)
	return v.(int)
}
`,
		"pkg/b/b.go": `package b

func caller(ctx context.Context, r runner) { _, _ = r.Ask(ctx, "k", 1) }
`,
		"pkg/c/c.go": `package c

import stdctx "context"

var root = stdctx.TODO()
`,
		"pkg/d/d.go": `package d

type deps struct{ fail func(int) }

type actor struct{ deps }

func wire(o owner) *actor { return &actor{deps: deps{fail: o.failAsk}} }

func (a *actor) Handle(ctx context.Context, key string, st *int, m int, fx *keyed.Effects[string, int]) {
	a.fail(m)
}

func (o owner) failAsk(m int) { _, _ = o.r.Ask(o.ctx, "k", m) }
`,
		"pkg/a/a_test.go":              "package a" + imports,
		"cmd/tool/main.go":             "package main" + imports,
		"internal/task/task.go":        "package task" + imports,
		"internal/testutil/srv/srv.go": "package srv" + imports,
		"pkg/a/atest/fake.go":          "package atest" + imports,
	}
}

func deleteFixtures() map[string]string {
	return map[string]string{
		"pkg/manager/holder_actor.go": `package manager

func remove(c client) error { return c.DeleteTorrent(ctx, "id") }
`,
		"pkg/debrid/providers/rd/rd.go": `package rd

func (r *RD) DeleteTorrent(ctx context.Context, id string) error { return r.inner.DeleteTorrent(ctx, id) }
`,
		"pkg/manager/entry_delete.go": `package manager

func (m *Manager) DeleteTorrent(ctx context.Context, key string, all bool) error { return nil }

func caller(m *Manager) error { return m.DeleteTorrent(ctx, "key", true) }
`,
		"pkg/manager/fake_test.go": `package manager

func (f *fake) DeleteTorrent(ctx context.Context, id string) error { return f.client.DeleteTorrent(ctx, id) }
`,
		"pkg/manager/prune.go": `package manager

func prune(c client) error { return c.DeleteTorrent(ctx, "id") }

func later(c client) func(context.Context, string) error { return c.DeleteTorrent }
`,
		"internal/core/outbox/x.go": `package outbox

func run(c client) error { return c.DeleteTorrent(ctx, "id") }
`,
	}
}

func concurrencyPlants() map[string]plant {
	return map[string]plant{
		"bare go statement": {
			guard: "goroutines",
			files: concurrencyFixtures(),
			want:  []string{"pkg/a/a.go:6:"},
		},
		"root context, also aliased": {
			guard: "contexts",
			files: concurrencyFixtures(),
			want:  []string{"pkg/a/a.go:7:", "pkg/c/c.go:5:"},
		},
		"Ask from a handler through a child task and a dependency field": {
			guard: "keyed asks",
			files: concurrencyFixtures(),
			want:  []string{"pkg/a/a.go:17:", "pkg/d/d.go:13:"},
		},
		"provider delete outside the holder": {
			guard: "provider deletes",
			files: deleteFixtures(),
			want:  []string{"pkg/manager/prune.go:3:", "pkg/manager/prune.go:5:"},
		},
	}
}

func codePlants() map[string]plant {
	const (
		store  = "package x\n\nimport \"github.com/sirrobot01/appendstore\"\n\nvar open = appendstore.Open\n"
		alias  = "package x\n\nimport kv `github.com/sirrobot01/appendstore`\n\nvar open = kv.Open\n"
		proof  = "package x\n\nimport _ \"github.com/sirrobot01/decypharr/internal/nntp/internal/answer\"\n"
		fakes  = "package x\n\nimport _ \"github.com/sirrobot01/decypharr/internal/nntp/answertest\"\n"
		logger = "package x\n\nimport _ \"log\"\n"
		skips  = `package x

var a = 1 //nolint:unused

//lint:ignore U1000 kept
var b = 2

var c = 3 // #nosec G101

// nolintlint is the linter that checks directives.
var d = 4

///nolint:unused
var e = 5

// // nolint
var f = 6
`
	)
	return map[string]plant{
		"store opened directly": {
			guard: "appendstore",
			files: map[string]string{"pkg/x/x.go": store, "internal/kvstore/x.go": store},
			want:  []string{"pkg/x/x.go:5:"},
		},
		"store opened through an alias": {
			guard: "appendstore",
			files: map[string]string{"pkg/x/x.go": alias, "internal/kvstore/x.go": alias},
			want:  []string{"pkg/x/x.go:5:"},
		},
		"sleep through a raw string import": {
			guard: "sleeps",
			files: map[string]string{
				"pkg/x/x.go": "package x\n\nimport clock `time`\n\nvar s = clock.Sleep\n",
			},
			want: []string{"pkg/x/x.go:5:"},
		},
		"dot imports of guarded packages": {
			guard: "dot imports",
			files: map[string]string{
				"pkg/x/x.go": `package x

import (
	. "context"
	. "errors"
	. "github.com/sirrobot01/appendstore"
	. "github.com/sirrobot01/decypharr/internal/nntp/answertest"
	. "log"
	. "net/http"
	. "strings"
)
`,
				"pkg/x/x_test.go": "package x_test\n\nimport . \"time\"\n",
			},
			want: []string{
				"pkg/x/x.go:4: dot import of context", "pkg/x/x.go:5: dot import of errors",
				"pkg/x/x.go:6: dot import of github.com/sirrobot01/appendstore",
				"pkg/x/x.go:7: dot import of", "pkg/x/x.go:8: dot import of log",
				"pkg/x/x.go:9: dot import of net/http", "pkg/x/x_test.go:3: dot import of time",
			},
		},
		"lint skips, also in a test": {
			guard: "lint skips",
			files: map[string]string{"pkg/x/x.go": skips, "pkg/x/x_test.go": "package x_test\n\n// nolint\n"},
			want: []string{
				"pkg/x/x.go:3:", "pkg/x/x.go:5:", "pkg/x/x.go:8:", "pkg/x/x.go:13:", "pkg/x/x.go:16:",
				"pkg/x/x_test.go:3:",
			},
		},
		"unverified TLS": {
			guard: "tls verification",
			files: map[string]string{
				"pkg/x/x.go":      "package x\n\nvar c = tls.Config{InsecureSkipVerify: true}\n",
				"pkg/x/y.go":      "package x\n\nfunc f() { c.InsecureSkipVerify = true }\n",
				"pkg/x/x_test.go": "package x_test\n\nvar c = tls.Config{InsecureSkipVerify: true}\n",
			},
			want: []string{"pkg/x/x.go:3:", "pkg/x/y.go:3:"},
		},
		"stdlib log outside main.go": {
			guard: "std log",
			files: map[string]string{"main.go": logger, "pkg/x/x.go": logger, "cmd/x/main.go": logger},
			want:  []string{"pkg/x/x.go:3:", "cmd/x/main.go:3:"},
		},
		"default HTTP client": {
			guard: "default http client",
			files: map[string]string{
				"pkg/x/x.go": `package x

import web "net/http"

var a = web.DefaultClient

var b, c, d, e = web.Get, web.Post, web.PostForm, web.Head

var f = web.MethodHead
`,
				"pkg/x/x_test.go": "package x_test\n\nimport \"net/http\"\n\nvar a = http.DefaultClient\n",
			},
			want: []string{
				"pkg/x/x.go:5: http.DefaultClient", "pkg/x/x.go:7: http.Get", "pkg/x/x.go:7: http.Post ",
				"pkg/x/x.go:7: http.PostForm", "pkg/x/x.go:7: http.Head",
			},
		},
		"shared default transport": {
			guard: "default http client",
			files: map[string]string{
				"pkg/x/x.go": `package x

import web "net/http"

var a = web.DefaultTransport

var b = web.DefaultTransport.(*web.Transport)

var c = &web.Client{Transport: web.DefaultTransport}

var d, _ = web.DefaultTransport.RoundTrip(nil)

var e = web.DefaultTransport.(*web.Transport).Clone()

var f, ok = web.DefaultTransport.(interface{ Clone() *web.Transport })
`,
				"pkg/x/x_test.go": "package x_test\n\nimport \"net/http\"\n\nvar a = http.DefaultTransport\n",
			},
			want: []string{"pkg/x/x.go:5:", "pkg/x/x.go:7:", "pkg/x/x.go:9:", "pkg/x/x.go:11:"},
		},
		"answers constructed elsewhere": {
			guard: "nntp answers",
			files: map[string]string{
				"internal/nntp/x.go":            proof,
				"internal/nntp/answertest/x.go": proof,
				"pkg/x/x.go":                    fakes,
				"pkg/x/x_internal_test.go":      fakes,
			},
			want: []string{"internal/nntp/x.go:3: only", "pkg/x/x.go:3: answertest"},
		},
		"answer home gone": {
			guard: "nntp answers",
			files: map[string]string{"internal/nntp/answer.go": "package nntp\n"},
			want:  []string{"checks nothing"},
		},
		"test file names": {
			guard: "test names",
			files: map[string]string{
				"pkg/x/white_test.go":          "package x\n",
				"pkg/x/black_internal_test.go": "package x_test\n",
				"pkg/x/export_test.go":         "package x\n",
				"pkg/x/ok_internal_test.go":    "package x\n",
				"pkg/x/ok_test.go":             "package x_test\n",
			},
			want: []string{"pkg/x/white_test.go:", "pkg/x/black_internal_test.go:"},
		},
		"new generated code": {
			guard: "generated code",
			files: map[string]string{
				"pkg/x/gen.go":   "// Code generated by tool. DO NOT EDIT.\n\npackage x\n",
				"pkg/x/asker.go": "package x\n\n//go:generate tool\n",
			},
			want: []string{"pkg/x/gen.go: generated code", "pkg/x/asker.go:3:"},
		},
	}
}

func sleepPlants() map[string]plant {
	const twice = "package x\n\nimport \"time\"\n\nfunc f() { time.Sleep(1) }\nfunc g() { time.Sleep(1) }\n"
	return map[string]plant{
		"new production sleep, aliased": {
			guard: "sleeps",
			files: map[string]string{"pkg/x/x.go": "package x\n\nimport clock \"time\"\n\nvar s = clock.Sleep\n"},
			want:  []string{"pkg/x/x.go:5:"},
		},
		"second sleep in an allowed file": {
			guard:  "sleeps",
			files:  map[string]string{"pkg/x/slept.go": twice},
			sleeps: map[string]int{"pkg/x/slept.go": 1},
			want:   []string{"pkg/x/slept.go:5:", "pkg/x/slept.go:6:"},
		},
		"allowed sleep removed": {
			guard:  "sleeps",
			files:  map[string]string{"pkg/x/slept.go": "package x\n"},
			sleeps: map[string]int{"pkg/x/slept.go": 1},
			want:   []string{"pkg/x/slept.go: stale allowlist entry"},
		},
		"test sleep outside a bubble": {
			guard: "test sleeps",
			files: map[string]string{"pkg/x/x_test.go": `package x_test

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestX(t *testing.T) {
	time.Sleep(time.Second)
	synctest.Test(t, func(t *testing.T) {
		go func() { time.Sleep(time.Second) }()
		time.Sleep(time.Second)
	})
	synctest.Test(t, bubbled)
	t.Run("plain", func(t *testing.T) { time.Sleep(time.Second) })
}

func bubbled(t *testing.T) { time.Sleep(time.Second) }

func helper() { time.Sleep(time.Second) }
`},
			want: []string{"pkg/x/x_test.go:10:", "pkg/x/x_test.go:16:", "pkg/x/x_test.go:21:"},
		},
	}
}

func bubblePlants() map[string]plant {
	const (
		head   = "package x_test\n\nimport (\n\t\"testing\"\n\t\"testing/synctest\"\n\t\"time\"\n)\n\n"
		sleeps = "func %s(t *testing.T) { time.Sleep(time.Second) }\n"
	)
	return map[string]plant{
		"bubbled helper also called directly": {
			guard: "test sleeps",
			files: map[string]string{"pkg/x/x_test.go": head + `func TestX(t *testing.T) {
	synctest.Test(t, mixed)
	mixed(t)
}

func mixed(t *testing.T) { time.Sleep(time.Second) }
`},
			want: []string{"pkg/x/x_test.go:14:"},
		},
		"bubbled helper passed on from another file": {
			guard: "test sleeps",
			files: map[string]string{
				"pkg/x/a_test.go": head + "func TestA(t *testing.T) { synctest.Test(t, shared) }\n\n" +
					fmt.Sprintf(sleeps, "shared"),
				"pkg/x/b_test.go": "package x_test\n\nimport \"testing\"\n\n" +
					"func TestB(t *testing.T) { t.Run(\"plain\", shared) }\n",
			},
			want: []string{"pkg/x/a_test.go:11:"},
		},
		"helper reached only through one that leaves the bubble": {
			guard: "test sleeps",
			files: map[string]string{"pkg/x/x_test.go": head + `func TestX(t *testing.T) {
	synctest.Test(t, outer)
	synctest.Test(t, inner)
	outer(t)
}

func outer(t *testing.T) { inner(t) }

func inner(t *testing.T) { time.Sleep(time.Second) }
`},
			want: []string{"pkg/x/x_test.go:17:"},
		},
		"local variable shadows the helper": {
			guard: "test sleeps",
			files: map[string]string{"pkg/x/x_test.go": head + `func TestX(t *testing.T) {
	shadowed := func(*testing.T) {}
	synctest.Test(t, shadowed)
}

func shadowed(t *testing.T) { time.Sleep(time.Second) }
`},
			want: []string{"pkg/x/x_test.go:14:"},
		},
	}
}

func verdictPlants() map[string]plant {
	const reads = `package x

import wire "github.com/sirrobot01/decypharr/internal/nntp"

var a, b = wire.IsArticleNotFoundError, wire.IsYencDecodeError

func f(err error) bool {
	typed, ok := errors.AsType[*wire.Error](err)
	var target *wire.Error
	return ok && errors.As(err, &target) && typed.Type == wire.ErrorTypeArticleNotFound
}
`
	gone := goneVerdictSymbols()
	var deleted strings.Builder
	deleted.WriteString("package x\n\n")
	want := make([]string, 0, len(gone))
	for i, name := range gone {
		fmt.Fprintf(&deleted, "var _ = %s\n", name)
		want = append(want, fmt.Sprintf("pkg/x/x_test.go:%d: %s was deleted", i+3, name))
	}
	return map[string]plant{
		"deleted verdict symbols, also in a test": {
			guard: "verdict symbols",
			files: map[string]string{
				"pkg/x/x_test.go": deleted.String(),
				"pkg/x/x.go":      "package x\n\n// VerdictOf is gone.\nvar a = \"VerdictOf\"\n",
			},
			want: want,
		},
		"Usenet.Touch declared and called": {
			guard: "verdict symbols",
			files: map[string]string{
				"pkg/x/x.go": `package x

func (u *Usenet) Touch(id string) {}

func (o other) Touch(id string) {}

func f(m manager, o other) { m.usenet.Touch("id"); o.Touch("id") }
`,
			},
			want: []string{"pkg/x/x.go:3: Usenet.Touch", "pkg/x/x.go:7: Usenet.Touch"},
		},
		"parser reads the error class": {
			guard: "verdict symbols",
			files: map[string]string{
				"pkg/usenet/parser/x.go":               reads,
				"pkg/usenet/parser/x_internal_test.go": reads,
				"pkg/usenet/x.go":                      reads,
			},
			want: []string{
				"pkg/usenet/parser/x.go:5: nntp.IsArticleNotFoundError",
				"pkg/usenet/parser/x.go:5: nntp.IsYencDecodeError",
				"pkg/usenet/parser/x.go:8: nntp.Error",
				"pkg/usenet/parser/x.go:9: nntp.Error",
			},
		},
	}
}

func repoPlants() map[string]plant {
	return map[string]plant{
		"built UI committed": {
			guard:   "built assets",
			tracked: map[string]string{"pkg/server/assets/build/vite/app.js": "0123"},
			want:    []string{"vite/app.js: the built UI"},
		},
		"placeholder changed in the index": {
			guard:   "built assets",
			tracked: map[string]string{"pkg/server/assets/build/.placeholder": "0123"},
			want:    []string{".placeholder: must stay tracked and empty"},
		},
		"indexer NZB committed": {
			guard:   "release files",
			tracked: map[string]string{"testdata/release.NZB": "0123"},
			want:    []string{"testdata/release.NZB: tracked NZB"},
		},
		"synthetic NZB replaced": {
			guard:   "release files",
			tracked: map[string]string{"pkg/usenet/manifest/testdata/pretty-printed.nzb": "0123"},
			want:    []string{"pretty-printed.nzb: differs from its pinned synthetic content"},
		},
		"new Go dependency": {
			guard:    "dependencies",
			manifest: "go.mod",
			new: "\nrequire example.com/new v1.0.0 // pinned\n\nrequire example.com/indirect v1.0.0 // indirect\n" +
				"\nrequire (\n\t// a note\n\texample.com/why v1.0.0 // indirect; rationale\n)\n",
			want: []string{"new direct dependency example.com/new"},
		},
		"new npm dependency": {
			guard:    "dependencies",
			manifest: "package.json",
			old:      `"devDependencies": {`,
			new:      `"devDependencies": {"left-pad": "1.3.0",`,
			want:     []string{"new dependency left-pad"},
		},
	}
}
