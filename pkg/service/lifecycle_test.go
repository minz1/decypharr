package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/service"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

func TestTheStoresStayOpenUntilTheirLastUserReturns(t *testing.T) {
	t.Parallel()
	cfg := servicetest.Config(t, nil)
	root := task.NewRoot(context.WithoutCancel(t.Context()), "generation", zerolog.Nop())
	svc, err := service.Start(root.Child("service"), cfg, logger.Discard())
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	if err = root.Child("http").Go("handler", func(context.Context) error { <-release; return nil }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err = root.Stop(ctx); !errors.Is(err, task.ErrStopTimeout) {
		t.Fatalf("Stop = %v, want ErrStopTimeout", err)
	}
	if err = svc.Runtime.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Store.ListGrabs(t.Context(), store.GrabFilter{}); err != nil {
		t.Fatalf("the store closed under a running handler: %v", err)
	}
	close(release)
	<-root.Done()
	if _, err = svc.Store.ListGrabs(t.Context(), store.GrabFilter{}); err == nil {
		t.Fatal("the store is still open after the last user returned")
	}
}
