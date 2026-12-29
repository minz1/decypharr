package archtest_test

func corePlants() map[string]plant {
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
	const deletes = `package x

func f(c client) { _ = c.DeleteTorrent(ctx, "id") }

var later = arr.BlocklistAndFail

func g(files client) { files.DeleteEpisodeFile(ctx, 1) }

func h() { DeleteTorrent("id") }

type DeleteTorrentIntent struct{ DeleteEpisodeFile bool }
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
		"error text": {
			guard: "v3 error-chain verdicts",
			files: errorTextFixtures(),
			want: []string{
				"internal/core/outbox/x.go:15: error text", "internal/core/outbox/x.go:16: error text",
				"internal/core/outbox/x.go:17: error text", "internal/core/outbox/x.go:18: error text",
				"internal/core/outbox/x.go:19: error text", "internal/core/outbox/x.go:20: error text",
			},
		},
		"error assertions": {
			guard: "v3 error-chain verdicts",
			files: errorAssertionFixtures(),
			want: []string{
				"internal/core/outbox/x.go:10: type assertion", "internal/core/outbox/x.go:12: type assertion",
				"internal/core/outbox/x.go:13: type assertion", "internal/core/outbox/x.go:14: type assertion",
				"internal/core/outbox/x.go:16: type assertion", "internal/core/outbox/x.go:18: type assertion",
			},
		},
		"destructive call outside the outbox": {
			guard: "v3 destructive calls",
			files: map[string]string{
				"internal/core/runtime/x.go":               deletes,
				"internal/core/x.go":                       deletes,
				"internal/core/outbox/x.go":                deletes,
				"internal/core/provider/rd/x.go":           deletes,
				"internal/core/arr/x.go":                   deletes,
				"internal/core/runtime/x_internal_test.go": deletes,
				"pkg/x/x.go":                               deletes,
			},
			want: []string{
				"internal/core/runtime/x.go:3: DeleteTorrent", "internal/core/runtime/x.go:5: BlocklistAndFail",
				"internal/core/runtime/x.go:7: DeleteEpisodeFile", "internal/core/runtime/x.go:9: DeleteTorrent",
				"internal/core/x.go:3: DeleteTorrent", "internal/core/x.go:5: BlocklistAndFail",
				"internal/core/x.go:7: DeleteEpisodeFile", "internal/core/x.go:9: DeleteTorrent",
			},
		},
	}
}

func errorTextFixtures() map[string]string {
	return map[string]string{
		"internal/core/boundary/x.go": `package boundary

type Failure struct{ Code int }

func (f *Failure) Error() string { return "failure" }

func Call() (int, error) { return 0, nil }
`,
		"internal/core/outbox/x.go": `package outbox

import (
	"log/slog"

	"example.com/remote"
	"example.com/zero"

	"github.com/sirrobot01/decypharr/internal/core/boundary"
)

type status struct{ Error string }

func f(err error, failure boundary.Failure, log zero.Logger, events *slog.Logger, st status) {
	_ = err.Error()
	_ = (failure.Error)()
	_ = remote.Call().Error()
	read := err.Error
	_ = error.Error(err)
	_, late := boundary.Call(); _ = late.Error()
	log.Error().Err(err).Msg("delivery failed")
	events.Error("delivery failed", "error", err)
	slog.Error("delivery failed", "error", err)
	_, _ = st.Error, read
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
	"example.com/remote"

	"github.com/sirrobot01/decypharr/internal/core/boundary"
)

func f(err error, event boundary.Event) {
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
}
`,
	}
}
