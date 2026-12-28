//go:build no_selfupdate

package ui

import (
	"context"
	"testing"
)

func TestSetupSelfUpdateDisabledBuild(t *testing.T) {
	c := &Controller{}
	c.upd.lockPath = "/nonexistent/update.lock"

	c.setupSelfUpdate("/opt/yave")

	got := c.upd.selfUpdate
	if !got.Disabled || got.DisabledReason != "Updates are managed by your package manager." {
		t.Fatalf("self-update = %+v, want it disabled with a reason", got)
	}
	if got.Updater != nil || got.Restart != nil || c.upd.guard != nil || c.upd.lockPath != "" {
		t.Fatalf("self-update = %+v, want no updater wiring and no lock", got)
	}
	if err := c.upd.cleanup(context.Background()); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
}

func assertNewSelfUpdate(t *testing.T, c *Controller) {
	t.Helper()
	if !c.upd.selfUpdate.Disabled || c.upd.guard != nil {
		t.Fatalf("self-update = %+v, want it disabled", c.upd.selfUpdate)
	}
}
