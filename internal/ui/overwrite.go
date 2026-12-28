package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"git.skobk.in/skobkin/yave/internal/ffmpeg"
)

// maxAutoRenameAttempts bounds the search for a free "_N" name.
const maxAutoRenameAttempts = 9999

// freeOutputBase finds the smallest "_N" suffix (name_1.mkv, name_2.mkv…)
// for which none of the targets derived from the renamed base exists and
// none is the input file. targetsFor maps a base to every file the export
// would write, so a multi-part export (…_1_part01.mkv, …) is renamed
// consistently as one unit. ok is false when no free name is found.
func freeOutputBase(base, input string, targetsFor func(base string) []string) (string, bool) {
	return freeOutputBaseExcept(base, input, targetsFor, nil)
}

// freeOutputBaseExcept is freeOutputBase with further paths treated as
// taken: a candidate is rejected when taken reports any of its targets.
// A nil taken means none.
func freeOutputBaseExcept(base, input string, targetsFor func(base string) []string, taken func(path string) bool) (string, bool) {
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for n := 1; n <= maxAutoRenameAttempts; n++ {
		candidate := fmt.Sprintf("%s_%d%s", stem, n, ext)
		free := true
		for _, target := range targetsFor(candidate) {
			if _, err := os.Lstat(target); err == nil || ffmpeg.SameFilePath(target, input) || (taken != nil && taken(target)) {
				free = false
				break
			}
		}
		if free {
			return candidate, true
		}
	}
	return "", false
}

// showOverwriteDialog asks what to do about existing outputs: replace
// them, write next to them under free names, or cancel. The list scrolls,
// so many conflicting parts cannot make the dialog taller than the window.
func (c *Controller) showOverwriteDialog(existing []string, onOverwrite, onRename func()) {
	c.newOverwriteDialog(overwritePromptMessage(existing), overwriteChoices{
		overwrite: onOverwrite, rename: onRename,
	})
}

// overwriteChoices are the answers of the overwrite dialog.
type overwriteChoices struct {
	overwrite, rename func()
	skip              func() // nil leaves the "Skip those files" button out
	cancel            func() // any other way the dialog closes; may be nil
}

// newOverwriteDialog shows the overwrite question. Exactly one of the choices
// is called once the dialog is closed, however that happens.
func (c *Controller) newOverwriteDialog(message string, choices overwriteChoices) dialog.Dialog {
	label := widget.NewLabel(message)
	label.Wrapping = fyne.TextWrapWord
	scroll := container.NewVScroll(label)
	scroll.SetMinSize(fyne.NewSize(520, 160))

	// All choices share the dialog's own button row, dismiss first as in
	// every Fyne dialog, then the destructive choice, then the safe
	// highlighted one last.
	d := dialog.NewCustomWithoutButtons("Overwrite output?", scroll, c.window)
	chosen, answered := choices.cancel, false
	d.SetOnClosed(func() {
		if answered {
			return
		}
		answered = true
		if chosen != nil {
			chosen()
		}
	})
	button := func(label string, choice func()) *widget.Button {
		return widget.NewButton(label, func() {
			chosen = choice
			d.Hide()
		})
	}
	cancel := button("Cancel", choices.cancel)
	overwrite := button("Overwrite", choices.overwrite)
	overwrite.Importance = widget.DangerImportance
	rename := button("Auto-rename", choices.rename)
	rename.Importance = widget.HighImportance
	buttons := []fyne.CanvasObject{cancel, overwrite}
	if choices.skip != nil {
		buttons = append(buttons, button("Skip those files", choices.skip))
	}
	d.SetButtons(append(buttons, rename))
	// Only the width is set: the height follows the content, so there is
	// no empty band between the message and the buttons.
	d.Resize(fyne.NewSize(600, d.MinSize().Height))
	d.Show()
	return d
}
