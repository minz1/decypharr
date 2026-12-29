package share

import (
	"context"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
)

const interruptWait = 10 * time.Second

type silentDebrid struct {
	provider.Client

	asked chan struct{}
}

func (silentDebrid) Provider() string { return librarytest.Provider }

func (silentDebrid) AccountID() string { return librarytest.Provider }

func (d silentDebrid) Poll(ctx context.Context, placement outcome.PlacementContext) provider.PollResult {
	close(d.asked)
	<-ctx.Done()
	return provider.PollResult{Observation: outcome.TransientError(placement, ctx.Err().Error())}
}

func TestAStoppingServerInterruptsABlockedRead(t *testing.T) {
	t.Parallel()
	servers := map[string]func(*library.Library, *Export) func(context.Context) error{
		"smb": func(_ *library.Library, export *Export) func(context.Context) error {
			return NewSMB(export, config.SMB{
				BindAddress: "127.0.0.1", Username: "user", Password: "password", ShareName: "share",
				AllowedNetworks: []string{"127.0.0.1"},
			}, zerolog.Nop()).Start
		},
		"nfs": func(shown *library.Library, export *Export) func(context.Context) error {
			return NewNFS(shown, export, config.NFS{
				BindAddress: "127.0.0.1", AllowedNetworks: []string{"127.0.0.1"},
			}, t.TempDir(), zerolog.Nop()).Start
		},
	}
	for name, build := range servers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			debrid := silentDebrid{asked: make(chan struct{})}
			shown, _ := librarytest.Open(t, library.Config{
				Links:        library.NewLinks([]library.LinkAccount{{Client: debrid}}, nil, zerolog.Nop()),
				StreamClient: &http.Client{},
			}, librarytest.Item("hash", "Show", librarytest.File("a.mkv", 100)))
			export, err := NewExport(
				task.NewRoot(t.Context(), "export", zerolog.Nop()), shown, config.ShareCache{}, zerolog.Nop())
			if err != nil {
				t.Fatal(err)
			}
			defer export.Close()
			file, err := export.FileSystem().OpenFile(t.Context(), "/__all__/Show/a.mkv", os.O_RDONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			served, read := make(chan error, 1), make(chan error, 1)
			start := build(shown, export)
			go func() { served <- start(ctx) }()
			go func() {
				_, readErr := file.Read(make([]byte, 10))
				read <- readErr
			}()
			<-debrid.asked
			cancel()
			<-served
			select {
			case err = <-read:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("the read ended with %v, want context.Canceled", err)
				}
			case <-time.After(interruptWait):
				t.Fatal("a blocked read outlived the server that serves it")
			}
		})
	}
}
