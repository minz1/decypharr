package server

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/sirrobot01/decypharr/internal/config"
)

// The server's whole drain has a slice of the stop budget of its own. A handler that ignores the forced close
// holds its own group open, but the services behind the server start stopping once the slice is spent.
func TestTheServicesStopOnceTheServerOverrunsItsSlice(t *testing.T) {
	t.Parallel()
	addr, port := freeAddr(t)
	svc, _ := testService(t, func(cfg *config.Config) {
		cfg.BindAddress = "127.0.0.1"
		cfg.Port = port
	})
	srv := testServer(t, svc)
	srv.shutdownGrace = 50 * time.Millisecond
	srv.drainSlice = 300 * time.Millisecond
	// The stop deadline is far away: only the server's own slice can end the wait.
	stop, cancelStop := context.WithTimeout(context.WithoutCancel(t.Context()), time.Hour)
	defer cancelStop()
	srv.SetStopContext(func() context.Context { return stop })

	root := newGroup(t)
	behind, g := root.Child("service"), root.Child("http")
	entered := make(chan struct{})
	release := make(chan struct{})
	srv.router = chi.NewRouter()
	srv.router.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "late")
	})
	if err := srv.Start(g); err != nil {
		t.Fatal(err)
	}
	go getWhenListening(t, "http://"+addr+"/")
	<-entered

	root.Close()
	select {
	case <-behind.Done():
	case <-time.After(stopTimeout):
		t.Fatal("a stuck handler held the service past the server's slice of the stop budget")
	}
	select {
	case <-root.Done():
		t.Fatal("the stop finished while a handler was still running")
	default:
	}
	close(release)
	select {
	case <-root.Done():
	case <-time.After(stopTimeout):
		t.Fatal("the stop outlived the last handler")
	}
}
