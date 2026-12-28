//go:build no_selfupdate

package ui

import (
	"context"

	fyneupdate "github.com/skobkin/go4updates/ui/fyne/update"
)

// newSelfUpdate is the wiring of package-manager builds. Nothing here imports
// selfupdate, so the binary contains no self-update code.
func newSelfUpdate(string) (fyneupdate.SelfUpdate, func(context.Context) error, error) {
	return fyneupdate.SelfUpdate{Disabled: true, DisabledReason: "Updates are managed by your package manager."},
		func(context.Context) error { return nil },
		nil
}
