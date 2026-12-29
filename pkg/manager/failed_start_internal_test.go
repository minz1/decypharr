package manager

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/task"
)

func TestAStartStoppedDuringConstructionReleasesTheCooldownFile(t *testing.T) {
	t.Parallel()
	root := task.NewRoot(context.WithoutCancel(t.Context()), "test", zerolog.Nop())
	t.Cleanup(func() { stopRoot(t, root) })
	store := testConfigStore(t, nil)
	stopDuringInit := func(m *Manager) { m.group.Close() }

	if _, err := New(root.Child("manager"), store, logger.Discard(), stopDuringInit); err == nil {
		t.Fatal("New succeeded on a stopped group")
	}

	cooldowns, err := openCooldownStore(filepath.Join(store.Get().Dir(), "db", cooldownFileName), zerolog.Nop())
	if err != nil {
		t.Fatalf("the cooldown file is still held: %v", err)
	}
	if err = cooldowns.close(); err != nil {
		t.Fatal(err)
	}
}
