package main

import (
	"fmt"
	"log/slog"
	"os"

	"fyne.io/fyne/v2/app"

	"git.skobk.in/skobkin/yave/internal/relaunch"
	"git.skobk.in/skobkin/yave/internal/resources"
	"git.skobk.in/skobkin/yave/internal/ui"
)

func main() {
	// Resolved before an update can replace the file under this name.
	executable, err := relaunch.Executable()
	if err != nil {
		slog.Warn("resolve executable path; restart after an update is unavailable", "error", err)
	}

	a := app.NewWithID("in.skobk.yave")
	a.SetIcon(resources.AppIcon())
	initialInput := ""
	if len(os.Args) > 1 {
		initialInput = os.Args[1]
	}
	controller, err := ui.New(a, initialInput, executable)
	if err != nil {
		fmt.Fprintln(os.Stderr, "YAVE:", err)
		os.Exit(1)
	}
	if controller.ShowAndRun() {
		if err := relaunch.Start(executable); err != nil {
			fmt.Fprintln(os.Stderr, "YAVE: restart after update:", err)
			os.Exit(1)
		}
	}
}
