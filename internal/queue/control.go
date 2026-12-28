package queue

import (
	"context"
	"sync"

	"git.skobk.in/skobkin/yave/internal/transcode"
)

// Control cancels a whole queue run. Both requests latch, so one arriving
// while no item is running still keeps the next one from starting. It is
// good for one run: create another to resume.
type Control struct {
	mu         sync.Mutex
	item       *transcode.RunControl
	canceled   bool
	terminated bool
	ctx        context.Context
	cancelCtx  context.CancelFunc
}

// NewControl returns a control with nothing requested.
func NewControl() *Control {
	c := &Control{}
	c.ctx, c.cancelCtx = context.WithCancel(context.Background())
	return c
}

// Context is canceled by RequestCancel and Terminate alike. It covers the
// work a caller does under this control before Run: probing and dialogs.
func (c *Control) Context() context.Context { return c.ctx }

// RequestCancel asks the running item to stop cleanly and starts no other.
func (c *Control) RequestCancel() {
	c.mu.Lock()
	c.canceled = true
	item := c.item
	c.mu.Unlock()
	c.cancelCtx()
	item.RequestCancel()
}

// Terminate force-stops the running item and starts no other.
func (c *Control) Terminate() {
	c.mu.Lock()
	c.terminated = true
	item := c.item
	c.mu.Unlock()
	c.cancelCtx()
	item.Terminate()
}

func (c *Control) requested() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.canceled || c.terminated
}

// attach makes item the target of later requests. It refuses once a request
// was made; checking and attaching in one step leaves no gap in which a
// request would reach neither.
func (c *Control) attach(item *transcode.RunControl) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.canceled || c.terminated {
		return false
	}
	c.item = item
	return true
}

func (c *Control) detach() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.item = nil
}
