package main

import (
	"errors"
	"sync"
	"time"
)

// dropGrace is how long after a failure Windows gets to report that it has
// torn the connection down.
var dropGrace = time.Second

// closeWait bounds a disconnect call.
const closeWait = 5 * time.Second

// connState tracks one Bluetooth connection, so that it is released exactly
// once: by the library when Windows reports a drop, or else by us.
type connState struct {
	down     chan struct{} // closed once the library has released it
	downOnce sync.Once
	released sync.Once
}

func newConnState() *connState { return &connState{down: make(chan struct{})} }

// markDown records that the connection dropped and the library released it.
func (c *connState) markDown() { c.downOnce.Do(func() { close(c.down) }) }

func (c *connState) isDown() bool { return c.downWithin(0) }

// downWithin waits up to d for the connection to drop.
func (c *connState) downWithin(d time.Duration) bool {
	select {
	case <-c.down:
		return true
	default:
	}
	if d <= 0 {
		return false
	}
	select {
	case <-c.down:
		return true
	case <-time.After(d):
		return false
	}
}

// release disconnects, unless the connection has dropped. The library
// disconnects by itself on a drop, before we hear of it, and a second
// disconnect at that point would use freed memory. So if the connection may be
// dropping, it waits a moment for the news first.
func (c *connState) release(mayBeDropping bool, disconnect func() error) {
	c.released.Do(func() {
		grace := time.Duration(0)
		if mayBeDropping {
			grace = dropGrace
		}
		if c.downWithin(grace) {
			return
		}
		if err := bounded(closeWait, disconnect); err != nil {
			debugf("disconnect: %v", err)
		}
	})
}

var errOtherMesh = errors.New("fixture belongs to a different mesh network")

// foreignProxies remembers fixtures found to be on another mesh.
type foreignProxies map[string]bool

// note records the outcome of trying a fixture. One of our own is never
// written off, as it may be paired again.
func (f foreignProxies) note(addr string, ours bool, err error) {
	if !ours && errors.Is(err, errOtherMesh) {
		f[addr] = true
	}
}
