package archtest_test

import "maps"

func corePlants() map[string]plant {
	out := errorPlants()
	maps.Copy(out, destructivePlants())
	maps.Copy(out, verdictDecodePlants())
	return out
}

func errorPlants() map[string]plant {
	const chain = `package x

import fault "errors"

func f(err error, target *failure) {
	_ = fault.Is(err, nil)
	_ = fault.As(err, &target)
	_, _ = fault.AsType[*failure](err)
	_ = fault.Unwrap(err)
	_ = fault.Join(err, fault.New("kept"))
}
`
	return map[string]plant{
		"error chain read in every policy package": {
			guard: "v3 error-chain verdicts",
			files: map[string]string{
				"internal/core/grab/x.go":               chain,
				"internal/core/outbox/deep/x.go":        chain,
				"internal/core/usenet/verdict/x.go":     chain,
				"internal/core/grab/x_internal_test.go": chain,
				"internal/core/usenet/x.go":             chain,
				"internal/core/store/x.go":              chain,
				"pkg/x/x.go":                            chain,
			},
			want: []string{
				"internal/core/grab/x.go:6: errors.Is", "internal/core/grab/x.go:7: errors.As;",
				"internal/core/grab/x.go:8: errors.AsType", "internal/core/grab/x.go:9: errors.Unwrap",
				"internal/core/outbox/deep/x.go:6: errors.Is", "internal/core/outbox/deep/x.go:7: errors.As;",
				"internal/core/outbox/deep/x.go:8: errors.AsType", "internal/core/outbox/deep/x.go:9: errors.Unwrap",
				"internal/core/usenet/verdict/x.go:6: errors.Is", "internal/core/usenet/verdict/x.go:7: errors.As;",
				"internal/core/usenet/verdict/x.go:8: errors.AsType",
				"internal/core/usenet/verdict/x.go:9: errors.Unwrap",
			},
		},
		"error methods": {
			guard: "v3 error-chain verdicts",
			files: errorMethodFixtures(),
			want: []string{
				"internal/core/outbox/x.go:14: error Error", "internal/core/outbox/x.go:15: error Error",
				"internal/core/outbox/x.go:16: error Error", "internal/core/outbox/x.go:17: error Error",
				"internal/core/outbox/x.go:18: error Error", "internal/core/outbox/x.go:19: error Error",
				"internal/core/outbox/x.go:20: error Unwrap", "internal/core/outbox/x.go:21: error Unwrap",
				"internal/core/outbox/x.go:22: error Unwrap",
				"internal/core/outbox/x.go:22: type assertion",
				"internal/core/outbox/x.go:23: error Unwrap", "internal/core/outbox/x.go:24: error Unwrap",
			},
		},
		"methods of values without a known type": {
			guard: "v3 error-chain verdicts",
			files: map[string]string{"internal/core/outbox/x.go": `package outbox

import "example.com/remote"

func f(log remote.Logger, failure *remote.Error) {
	_ = remote.Call().Error()
	read := failure.Error; _ = read()
	_ = failure.Unwrap()
	log.Error().Err(failure).Msg("delivery failed")
	log.Error("delivery failed", failure)
	_ = remote.Error()
	_ = remote.Unwrap()
}
`},
			want: []string{
				"internal/core/outbox/x.go:6: error Error", "internal/core/outbox/x.go:7: error Error",
				"internal/core/outbox/x.go:8: error Unwrap",
			},
		},
		"error assertions": {
			guard: "v3 error-chain verdicts",
			files: errorAssertionFixtures(),
			want: []string{
				"internal/core/outbox/x.go:12: type assertion", "internal/core/outbox/x.go:14: type assertion",
				"internal/core/outbox/x.go:15: type assertion", "internal/core/outbox/x.go:16: type assertion",
				"internal/core/outbox/x.go:18: type assertion", "internal/core/outbox/x.go:20: type assertion",
			},
		},
	}
}

func errorMethodFixtures() map[string]string {
	return map[string]string{
		"internal/core/boundary/x.go": `package boundary

type Failure struct{ Code int }

func (f *Failure) Error() string { return "failure" }

func Call() (int, error) { return 0, nil }
`,
		"internal/core/outbox/x.go": `package outbox

import (
	"log/slog"
	"net/url"

	"github.com/sirrobot01/decypharr/internal/core/boundary"
)

type status struct{ Error string }

func f(err error, failure boundary.Failure, events *slog.Logger, st status, option interface{ Unwrap() int }, single interface{ Unwrap() error }, multi interface{ Unwrap() []error }) {
	parsed := &url.Error{}
	_ = err.Error()
	_ = (failure.Error)()
	read := err.Error; _ = read()
	_ = error.Error(err)
	_, late := boundary.Call(); _ = late.Error()
	_ = parsed.Error()
	_ = parsed.Unwrap()
	unwrap := parsed.Unwrap; _ = unwrap()
	_ = parsed.Unwrap().(interface{ Error() string })
	_ = single.Unwrap()
	_ = multi.Unwrap()
	events.Error("delivery failed", "error", err)
	slog.Error("delivery failed", "error", err)
	_, _ = st.Error, option.Unwrap()
}
`,
	}
}

func errorAssertionFixtures() map[string]string {
	return map[string]string{
		"internal/core/boundary/x.go": `package boundary

type Event interface{ event() }

func Call() (int, error) { return 0, nil }

func Next() Event { return nil }
`,
		"internal/core/outbox/x.go": `package outbox

import (
	"context"

	"example.com/remote"

	"github.com/sirrobot01/decypharr/internal/core/boundary"
)

func f(ctx context.Context, err error, event boundary.Event) {
	switch err.(type) {
	}
	_, _ = err.(interface{ Timeout() bool })
	_, _ = any(err).(interface{ Timeout() bool })
	_, late := boundary.Call(); _, _ = late.(interface{ Timeout() bool })
	var hidden any = err
	switch hidden.(type) {
	}
	_, _ = remote.Call().(interface{ Timeout() bool })
	switch event.(type) {
	}
	_, _ = boundary.Next().(interface{ Deadline() int })
	_, _ = ctx.(interface{ Stop() })
}
`,
	}
}

func destructivePlants() map[string]plant {
	const (
		everything = `package x

import "os"

func f(c client) { _ = c.DeleteTorrent(ctx, "id") }

var later = arr.BlocklistAndFail

func g(c client) { c.DeleteEpisodeFile(ctx, 1); DeleteTorrent("id") }

func h(c client) { _ = c.FailGrab(ctx, 1) }

func cleanup(dir string) error { return os.RemoveAll(dir) }

type FailGrabIntent struct{ DeleteEpisodeFile bool }
`
		provider = `package x

type client interface{ DeleteTorrent(id string) error }

func (a *Adapter) DeleteTorrent(id string) error { return a.wire.DeleteTorrent(id) }

func (a *Adapter) Poll(id string) { _ = a.wire.DeleteTorrent(id) }

func (a *Adapter) FailGrab(id int) { _ = a.wire.FailGrab(id) }

func RemoveAll(dir string) error { return os.RemoveAll(dir) }

var remove = wire.DeleteTorrent
`
		arr = `package x

func (c *Client) FailGrab(id int) error { return c.wire.FailGrab(id) }

func (c *Client) BlocklistAndFail(id int) error { return c.wire.BlocklistAndFail(id) }

func (c *Client) DeleteEpisodeFile(id int) error { return c.wire.DeleteEpisodeFile(id) }

func (c *Client) Reacquire(id int) error { return c.DeleteEpisodeFile(id) }

func (c *Client) DeleteTorrent(id string) error { return c.wire.DeleteTorrent(id) }

func (c *Client) RemoveAll(dir string) error { return os.RemoveAll(dir) }
`
	)
	return map[string]plant{
		"destructive call outside the outbox": {
			guard: "v3 destructive calls",
			files: map[string]string{
				"internal/core/runtime/x.go":               everything,
				"internal/v3/x.go":                         everything,
				"internal/core/outbox/x.go":                everything,
				"internal/core/runtime/x_internal_test.go": everything,
				"pkg/x/x.go":                               everything,
			},
			want: []string{
				"internal/core/runtime/x.go:5: DeleteTorrent", "internal/core/runtime/x.go:7: BlocklistAndFail",
				"internal/core/runtime/x.go:9: DeleteEpisodeFile", "internal/core/runtime/x.go:9: DeleteTorrent",
				"internal/core/runtime/x.go:11: FailGrab", "internal/core/runtime/x.go:13: RemoveAll",
				"internal/v3/x.go:5: DeleteTorrent", "internal/v3/x.go:7: BlocklistAndFail",
				"internal/v3/x.go:9: DeleteEpisodeFile", "internal/v3/x.go:9: DeleteTorrent",
				"internal/v3/x.go:11: FailGrab", "internal/v3/x.go:13: RemoveAll",
			},
		},
		"provider poll deletes a torrent": {
			guard: "v3 destructive calls",
			files: map[string]string{"internal/core/provider/rd/x.go": provider},
			want: []string{
				"internal/core/provider/rd/x.go:7: DeleteTorrent", "internal/core/provider/rd/x.go:9: FailGrab",
				"internal/core/provider/rd/x.go:11: RemoveAll", "internal/core/provider/rd/x.go:13: DeleteTorrent",
			},
		},
		"arr reacquire deletes a file": {
			guard: "v3 destructive calls",
			files: map[string]string{"internal/core/arr/x.go": arr},
			want: []string{
				"internal/core/arr/x.go:9: DeleteEpisodeFile", "internal/core/arr/x.go:11: DeleteTorrent",
				"internal/core/arr/x.go:13: RemoveAll",
			},
		},
	}
}

func verdictDecodePlants() map[string]plant {
	const (
		forged = `package x

import stored "github.com/sirrobot01/decypharr/internal/core/outcome/persisted"

func f() { _, _ = stored.DecodeVerdict("articles_missing") }
`
		decoder = `package x

func UnmarshalText(text []byte) error { return nil }

func (v *ReleaseVerdict) UnmarshalText(text []byte) error { return nil }

func (v *ReleaseVerdict) UnmarshalJSON(text []byte) error { return nil }
`
	)
	return map[string]plant{
		"stored verdict read outside store and outbox": {
			guard: "v3 verdict decoding",
			files: map[string]string{
				"internal/core/grab/x.go":               forged,
				"internal/core/usenet/x.go":             forged,
				"internal/v3/x.go":                      forged,
				"pkg/x/x.go":                            forged,
				"internal/core/store/x.go":              forged,
				"internal/core/outbox/deep/x.go":        forged,
				"internal/core/grab/x_internal_test.go": forged,
			},
			want: []string{
				"internal/core/grab/x.go: stored verdict", "internal/core/usenet/x.go: stored verdict",
				"internal/v3/x.go: stored verdict", "pkg/x/x.go: stored verdict",
			},
		},
		"sealed verdict decodes itself": {
			guard: "v3 verdict decoding",
			files: map[string]string{
				"internal/core/outcome/internal/sealed/x.go": decoder,
				"internal/core/store/x.go":                   decoder,
			},
			want: []string{
				"internal/core/outcome/internal/sealed/x.go:5: UnmarshalText",
				"internal/core/outcome/internal/sealed/x.go:7: UnmarshalJSON",
			},
		},
	}
}
