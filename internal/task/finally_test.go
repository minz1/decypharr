package task_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/task"
)

func hold(t *testing.T, group *task.Group, name string) func() {
	t.Helper()
	held := make(chan struct{})
	if err := group.Go(name, func(context.Context) error { <-held; return nil }); err != nil {
		t.Fatal(err)
	}
	return func() { close(held) }
}

func closed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func TestFinalizersWaitForTheWholeTreeEvenAfterADeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := task.NewRoot(t.Context(), "root", zerolog.Nop())
		var order []string
		for _, name := range []string{"first", "second"} {
			if err := root.Child("owner").Root().Finally(name, func() error {
				order = append(order, name)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		release := hold(t, root.Child("user"), "stuck")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := root.Stop(ctx); !errors.Is(err, task.ErrStopTimeout) {
			t.Fatalf("Stop = %v, want ErrStopTimeout", err)
		}
		synctest.Wait()
		if len(order) != 0 || closed(root.Done()) {
			t.Fatalf("finalized %v with a task still running", order)
		}
		release()
		<-root.Done()
		if len(order) != 2 || order[0] != "second" || order[1] != "first" {
			t.Fatalf("finalized %v, want the newest first", order)
		}
	})
}

func TestAFinalizerFailureIsRecorded(t *testing.T) {
	t.Parallel()
	root, _ := newRoot(t)
	if err := root.Finally("fails", func() error { return errBoom }); err != nil {
		t.Fatal(err)
	}
	if err := root.Finally("panics", func() error { panic("finalizer") }); err != nil {
		t.Fatal(err)
	}
	stop(t, root)
	if root.Err() == nil {
		t.Fatal("a failed finalizer left no error")
	}
	if err := root.Finally("late", func() error { return nil }); !errors.Is(err, task.ErrStopped) {
		t.Fatalf("Finally on a stopped group = %v, want ErrStopped", err)
	}
}

func TestAnOverrunChildLetsTheNextOneStopButHoldsTheParentOpen(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := task.NewRoot(t.Context(), "root", zerolog.Nop())
		older, slow := root.Child("older"), root.Child("slow")
		release := hold(t, slow, "stuck")
		root.Close()
		synctest.Wait()
		if closed(older.Done()) {
			t.Fatal("the older child stopped before the newer one")
		}
		slow.Overrun()
		slow.Overrun()
		synctest.Wait()
		if !closed(older.Done()) {
			t.Fatal("an overrun child still holds its sibling")
		}
		if closed(root.Done()) {
			t.Fatal("the parent finished before the overrun child")
		}
		release()
		<-root.Done()
	})
}
