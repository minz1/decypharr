package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/task"
)

// A handler that never returns fails the stop at its deadline, and the server's
// group stays open until the handler returns, so nothing the handler uses is
// closed under it and no reload proceeds over it.
func TestAStuckHandlerFailsTheStopAndHoldsTheGroup(t *testing.T) {
	t.Parallel()
	addr, port := freeAddr(t)
	svc, _ := testService(t, func(cfg *config.Config) {
		cfg.BindAddress = "127.0.0.1"
		cfg.Port = port
	})
	srv := testServer(t, svc)
	// The grace period alone would outlast the test; only the stop context ends the wait.
	srv.shutdownGrace = time.Hour
	stop, cancelStop := context.WithTimeout(context.WithoutCancel(t.Context()), 300*time.Millisecond)
	defer cancelStop()
	srv.SetStopContext(func() context.Context { return stop })

	g := newGroup(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	srv.router = chi.NewRouter()
	srv.router.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release // ignores the request context
		_, _ = io.WriteString(w, "late")
	})
	if err := srv.Start(g); err != nil {
		t.Fatal(err)
	}
	go getWhenListening(t, "http://"+addr+"/")
	<-entered

	if err := g.Stop(stop); !errors.Is(err, task.ErrStopTimeout) {
		t.Fatalf("Stop = %v, want ErrStopTimeout", err)
	}
	select {
	case <-g.Done():
		t.Fatal("the group finished while a handler was still running")
	default:
	}
	close(release)
	select {
	case <-g.Done():
	case <-time.After(stopTimeout):
		t.Fatal("the group outlived its last handler")
	}
}
