package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"git.skobk.in/skobkin/yave/internal/queue"
)

const (
	// queueMaxHeight caps the list so that a long queue scrolls instead
	// of growing the window or squeezing out the media panel.
	queueMaxHeight = 170
	// A queue row's tooltip is bounded: the window's minimum size includes
	// the tooltip's, shown or not, and a note may hold all of ffprobe's
	// complaints.
	tooltipMaxTextWidth = 560
	tooltipMaxLines     = 8
)

// queueRow is one reused row of the queue list.
type queueRow struct {
	id     queue.ID
	icon   *widget.Icon
	name   *widget.Label
	status *widget.Label
	pick   *tipButton // lies under the labels: loads the file, shows the tooltip
	skip   *tipButton
	remove *tipButton
	view   fyne.CanvasObject
	tip    string
	// shown is what the icon and status were last made from, so that an
	// unchanged row is not redrawn, nor a finished file measured again.
	shown string
}

// queueActive reports whether the window is in queue mode: files are queued,
// or a queue run goes, even one whose rows were all removed meanwhile.
func (c *Controller) queueActive() bool { return c.queueRunning || len(c.queue.Items()) > 0 }

// buildQueuePanel creates the Input tab's queue panel, hidden until files
// are queued.
func (c *Controller) buildQueuePanel() {
	c.queueHeader = titleLabel("")
	c.queueStop = widget.NewCheck("Stop on first error", c.stopOnFirstError.Store)
	c.queueClear = widget.NewButton("Clear", c.clearQueue)
	c.queueRows = container.New(layout.NewCustomPaddedVBoxLayout(segmentRowGap))
	c.queueScroll = container.NewVScroll(c.queueRows)
	header := container.NewHBox(c.queueHeader, layout.NewSpacer(), c.queueStop, c.queueClear)
	c.queuePanel = newSurface(container.NewVBox(header, c.queueScroll))
	c.queuePanel.Hide()
}

// updateQueuePanel mirrors items, the queue's snapshot, into the panel. It
// reuses the row widgets while the count is unchanged. Called from refresh().
func (c *Controller) updateQueuePanel(items []queue.Item) {
	if c.queuePanel == nil {
		return
	}
	setShown(c.queuePanel, len(items) > 0)
	resized := !slices.EqualFunc(c.queueRowViews, items, func(row *queueRow, item queue.Item) bool { return row.id == item.ID })
	if resized {
		c.resizeQueueRows(items)
	}
	if len(items) == 0 {
		c.queueScroll.ScrollToTop()
		return
	}
	header := fmt.Sprintf("Queue: %d files", len(items))
	if len(items) == 1 {
		header = "Queue: 1 file"
	}
	setText(c.queueHeader, header)
	setEnabledIfChanged(c.queueClear, !c.queueRunning)
	for i, item := range items {
		c.updateQueueRow(c.queueRowViews[i], item)
	}
	height := min(c.queueRows.MinSize().Height, queueMaxHeight)
	if c.queueScroll.MinSize().Height != height {
		c.queueScroll.SetMinSize(fyne.NewSize(0, height))
	}
	if resized {
		// The scroll keeps its offset, which may now lie past the last row.
		offset := min(c.queueScroll.Offset.Y, max(0, c.queueRows.MinSize().Height-height))
		c.queueScroll.ScrollToOffset(fyne.NewPos(0, offset))
	}
}

// resizeQueueRows drops the rows of removed items and adds rows at the end
// for new ones, so that each item keeps its widgets and the rows below a
// removed one are not rewritten.
//
// The list is laid out directly and only marked for painting: refreshing the
// container would redraw every widget in it, which takes about a second with
// a thousand rows. Adding rows one by one takes quadratic time.
func (c *Controller) resizeQueueRows(items []queue.Item) {
	c.tips.cancel() // its anchor may be on the way out
	queued := make(map[queue.ID]bool, len(items))
	for _, item := range items {
		queued[item.ID] = true
	}
	c.queueRowViews = slices.DeleteFunc(c.queueRowViews, func(row *queueRow) bool { return !queued[row.id] })
	for i := len(c.queueRowViews); i < len(items); i++ {
		row := c.newQueueRow()
		row.id = items[i].ID
		c.queueRowViews = append(c.queueRowViews, row)
	}
	objects := make([]fyne.CanvasObject, len(c.queueRowViews))
	for i, row := range c.queueRowViews {
		objects[i] = row.view
	}
	c.queueRows.Objects = objects
	c.queueRows.Layout.Layout(objects, c.queueRows.Size())
	canvas.Refresh(c.queueRows)
}

func (c *Controller) newQueueRow() *queueRow {
	row := &queueRow{icon: widget.NewIcon(nil), name: widget.NewLabel(""), status: widget.NewLabel("")}
	row.name.Truncation = fyne.TextTruncateEllipsis
	row.status.Truncation = fyne.TextTruncateEllipsis
	tip := func() string { return tooltipText(row.tip) }
	row.pick = newTipButtonFunc(c.tips, nil, tip, func() { c.selectQueueItem(row.id) })
	row.skip = newTipButton(c.tips, theme.MediaSkipNextIcon(), "Skip this file", func() { c.skipQueueItem(row.id) })
	row.remove = newTipButton(c.tips, theme.DeleteIcon(), "Remove from the queue", func() { c.removeQueueItem(row.id) })
	// Labels take no pointer events, so the button under them gets the
	// taps and hovers over the whole row.
	text := container.NewBorder(nil, nil, row.icon, nil, container.NewGridWithColumns(2, row.name, row.status))
	row.view = compact(container.NewBorder(nil, nil, nil,
		container.NewHBox(row.skip, row.remove), container.NewStack(row.pick, text)))
	return row
}

func (c *Controller) updateQueueRow(row *queueRow, item queue.Item) {
	row.id = item.ID
	setText(row.name, oneLine(filepath.Base(item.Input)))

	current := item.ID == c.queueCurrent
	importance := widget.LowImportance
	if current {
		importance = widget.MediumImportance
	}
	if row.pick.Importance != importance {
		row.pick.Importance = importance
		row.pick.Refresh()
		row.name.TextStyle.Bold = current
		row.name.Refresh()
	}

	percent := 0
	if item.Status == queue.StatusRunning {
		percent = c.queuePercent
	}
	shown := fmt.Sprintf("%d %d %d %q %q", item.ID, item.Status, percent, item.Note, item.Outputs)
	if row.shown != shown {
		row.shown = shown
		icon, tone := queueStatusStyle(item.Status)
		row.icon.SetResource(icon)
		status := queueStatusText(item, percent)
		row.status.Importance = tone
		row.status.SetText(status)
		row.status.Refresh()
		// The tooltip leaves the percent out: an open one would be rewritten
		// on every step of the progress.
		if item.Status == queue.StatusRunning {
			status = queueStatusText(item, -1)
		}
		if tip := item.Input + "\n" + status; tip != row.tip {
			row.tip = tip
			c.tips.update(row.pick, row.pick.tip)
		}
	}

	running := item.Status == queue.StatusRunning
	setEnabledIfChanged(row.skip, item.Status == queue.StatusPending || (running && c.queueRunning))
	setEnabledIfChanged(row.remove, !running)
}

// queueStatusText says where a queued file stands. percent is that of the
// running file, negative when unknown.
func queueStatusText(item queue.Item, percent int) string {
	note := oneLine(item.Note)
	with := func(text, separator string) string {
		if note == "" {
			return text
		}
		return text + separator + note
	}
	switch item.Status {
	case queue.StatusPending:
		if note != "" {
			return note
		}
		return "Pending"
	case queue.StatusRunning:
		text := "Converting"
		if percent >= 0 {
			text = fmt.Sprintf("Converting %d%%", percent)
		}
		return with(text, " · ")
	case queue.StatusDone:
		switch len(item.Outputs) {
		case 0:
			return "Done"
		case 1:
			text := "Done → " + oneLine(filepath.Base(item.Outputs[0]))
			if info, err := os.Stat(item.Outputs[0]); err == nil {
				text += " (" + formatByteSize(info.Size()) + ")"
			}
			return text
		default:
			return fmt.Sprintf("Done → %d files", len(item.Outputs))
		}
	case queue.StatusFailed:
		return with("Failed", ": ")
	case queue.StatusSkipped:
		return with("Skipped", ": ")
	}
	return ""
}

// queueStatusStyle picks the icon and text tone of a status.
func queueStatusStyle(status queue.Status) (fyne.Resource, widget.Importance) {
	switch status {
	case queue.StatusRunning:
		return theme.NewPrimaryThemedResource(theme.MediaPlayIcon()), widget.MediumImportance
	case queue.StatusDone:
		return theme.NewSuccessThemedResource(theme.ConfirmIcon()), widget.MediumImportance
	case queue.StatusFailed:
		return theme.NewErrorThemedResource(theme.ErrorIcon()), widget.DangerImportance
	case queue.StatusSkipped:
		return theme.NewWarningThemedResource(theme.MediaSkipNextIcon()), widget.WarningImportance
	default:
		return theme.RadioButtonIcon(), widget.MediumImportance
	}
}

// tooltipText wraps text to tooltipMaxTextWidth and cuts it after
// tooltipMaxLines.
func tooltipText(text string) string {
	var lines []string
	for line := range strings.SplitSeq(text, "\n") {
		runes := []rune(line)
		for {
			if len(lines) == tooltipMaxLines {
				lines[len(lines)-1] = withEllipsis(lines[len(lines)-1])
				return strings.Join(lines, "\n")
			}
			n := fittingRunes(runes)
			lines = append(lines, string(runes[:n]))
			if runes = runes[n:]; len(runes) == 0 {
				break
			}
		}
	}
	return strings.Join(lines, "\n")
}

func tooltipTextWidth(text string) float32 {
	return fyne.MeasureText(text, theme.TextSize(), fyne.TextStyle{}).Width
}

// fittingRunes is how many of runes one tooltip line holds, at least one.
func fittingRunes(runes []rune) int {
	var width float32
	for i, r := range runes {
		width += tooltipTextWidth(string(r))
		if width > tooltipMaxTextWidth && i > 0 {
			return i
		}
	}
	return len(runes)
}

// withEllipsis ends line with "…", shortening it to keep it within width.
func withEllipsis(line string) string {
	runes := []rune(line)
	for len(runes) > 0 && tooltipTextWidth(string(runes)+"…") > tooltipMaxTextWidth {
		runes = runes[:len(runes)-1]
	}
	return string(runes) + "…"
}

func setText(label *widget.Label, text string) {
	if label.Text != text {
		label.SetText(text)
	}
}

func setEnabledIfChanged(w fyne.Disableable, enabled bool) {
	if w.Disabled() == enabled {
		setEnabled(w, enabled)
	}
}

// selectQueueItem makes a queued file the current input, to show its media
// information and command. The recent list and the last run's result stay.
func (c *Controller) selectQueueItem(id queue.ID) {
	for _, item := range c.queue.Items() {
		if item.ID != id {
			continue
		}
		c.queueCurrent = id
		if item.Input == c.inputPath {
			c.refresh()
		} else {
			c.loadInput(item.Input, false)
		}
		return
	}
}

// setQueuePercent shows the running file's progress, negative when unknown.
func (c *Controller) setQueuePercent(percent int) {
	c.queuePercent = percent
	c.updateQueuePanel(c.queue.Items())
}

func (c *Controller) skipQueueItem(id queue.ID) {
	c.queue.Skip(id)
	c.refresh()
}

func (c *Controller) removeQueueItem(id queue.ID) {
	// The run's summary counts skipped files, also once their row is gone.
	if r := c.activeQueueRun; r != nil && !r.skippedBefore[id] {
		items := c.queue.Items()
		i := slices.IndexFunc(items, func(item queue.Item) bool { return item.ID == id })
		if i >= 0 && items[i].Status == queue.StatusSkipped {
			r.noteRemoved(items[i])
		}
	}
	c.queue.Remove(id)
	c.refresh()
}

func (c *Controller) clearQueue() {
	if c.queueRunning {
		return
	}
	c.queue.Clear()
	c.refresh()
}
