package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	errNoLink = errors.New("server is still connecting to the lights")
	errBusy   = errors.New("server is busy")
)

// idlePoll is how often an idle link is checked for a drop.
const idlePoll = 500 * time.Millisecond

type dialFunc func() (link, error)

// stepFunc runs one piece of work on the link.
type stepFunc func(step func(link) error) error

// linkManager keeps one link up and lets one request at a time use it.
//
// Only run dials, and only while there is no link. Only the holder of the turn
// uses or closes the link, so nothing closes it mid-write and steps never
// overlap.
type linkManager struct {
	dial                dialFunc
	backoff, maxBackoff time.Duration // between failed dials

	turn    chan struct{} // holds one value while the turn is taken
	lost    chan struct{} // tells run the link was discarded
	wake    chan struct{} // a request wants a link: dial without backing off
	stopped chan struct{} // closed when run is told to stop

	// Only the holder of the turn touches these.
	answered bool // a light has answered on the current link
	silent   link // to be discarded at the end of the request

	mu  sync.Mutex
	cur link          // nil while disconnected
	up  chan struct{} // closed while cur is set
}

func newLinkManager(dial dialFunc) *linkManager {
	return &linkManager{
		dial:       dial,
		backoff:    time.Second,
		maxBackoff: 30 * time.Second,
		turn:       make(chan struct{}, 1),
		lost:       make(chan struct{}, 1),
		wake:       make(chan struct{}, 1),
		stopped:    make(chan struct{}),
		up:         make(chan struct{}),
	}
}

// run keeps a link up until ctx ends, and closes it before returning. A dial
// already under way is finished first, as it can't be interrupted.
func (m *linkManager) run(ctx context.Context) {
	defer m.stop()
	delay := m.backoff
	for ctx.Err() == nil {
		select {
		case <-m.wake: // this dial serves whoever asked before it
		default:
		}
		l, err := noPanic(m.dial)
		if err != nil {
			debugf("connect: %v (next try in %s)", err, delay)
			select {
			case <-ctx.Done():
			case <-m.wake:
			case <-time.After(delay):
			}
			delay = min(2*delay, m.maxBackoff)
			continue
		}
		delay = m.backoff
		m.mu.Lock()
		m.cur = l
		close(m.up)
		m.mu.Unlock()
		m.watch(ctx, l)
	}
}

// watch returns once l has been discarded or ctx ends.
func (m *linkManager) watch(ctx context.Context, l link) {
	tick := time.NewTicker(idlePoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.lost:
			return
		case <-tick.C:
		}
		if l.alive() {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-m.lost: // the request holding the turn discarded it
			return
		case m.turn <- struct{}{}:
		}
		m.discard(l) // unless a request got there first
		<-m.turn
	}
}

// stop turns away waiting requests, then closes the link once the step in
// progress, if any, is over.
func (m *linkManager) stop() {
	close(m.stopped)
	m.turn <- struct{}{}
	if l, _ := m.current(); l != nil {
		m.discard(l)
	}
	<-m.turn
}

// discard closes l if it is still the current link. The caller holds the turn.
func (m *linkManager) discard(l link) {
	if cur, _ := m.current(); cur != l {
		return
	}
	m.answered = false
	l.close() // before cur is cleared, so before run can dial again
	m.mu.Lock()
	m.cur, m.up = nil, make(chan struct{})
	m.mu.Unlock()
	select {
	case m.lost <- struct{}{}:
	default:
	}
}

// heard notes how many lights answered a status query on l. A link can be up
// and yet carry no replies, so one that nothing answered on is replaced after
// this request. It is kept if only some lights were asked (not everyone) and
// it has worked before, as those may just be off. The caller holds the turn.
func (m *linkManager) heard(l link, replies int, everyone bool) {
	switch {
	case replies > 0:
		m.answered = true
	case everyone || !m.answered:
		m.silent = l
	}
}

// dropSilent discards the link if heard found it wanting. The caller holds the
// turn.
func (m *linkManager) dropSilent() {
	if m.silent != nil {
		debugf("no light answered, replacing the link")
		m.discard(m.silent)
		m.silent = nil
	}
}

func (m *linkManager) current() (link, chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cur, m.up
}

func (m *linkManager) connected() bool {
	l, _ := m.current()
	return l != nil && l.alive()
}

// tooLate is the error for a request that ran out of time.
func (m *linkManager) tooLate() error {
	if m.connected() {
		return errBusy
	}
	return errNoLink
}

// pending is what one request's steps share. The request holds the turn.
type pending struct {
	ctx     context.Context
	started bool // a step has run
	woke    bool // it has cut the backoff short once
}

// wait returns the link, waiting for one until the request's ctx ends. With
// onTime set it also refuses a link that is already up once ctx has ended.
func (m *linkManager) wait(p *pending, onTime bool) (link, error) {
	for {
		l, up := m.current()
		select {
		case <-m.stopped:
			return nil, errNoLink
		default:
		}
		late := p.ctx.Err() != nil
		if l != nil && !(onTime && late) {
			return l, nil
		}
		if late {
			return nil, m.tooLate()
		}
		if !p.woke {
			p.woke = true
			select {
			case m.wake <- struct{}{}:
			default:
			}
		}
		select {
		case <-up:
		case <-p.ctx.Done():
		case <-m.stopped:
		}
	}
}

// request gives fn the turn, in arrival order. ctx bounds the wait for the turn
// and for a link; fn's calls to do run its steps on the link.
func (m *linkManager) request(ctx context.Context, fn func(do stepFunc) error) error {
	select {
	case m.turn <- struct{}{}: // blocked senders are served first come, first served
	case <-ctx.Done():
		return m.tooLate()
	}
	defer func() { <-m.turn }()
	defer m.dropSilent()
	if ctx.Err() != nil {
		return m.tooLate()
	}
	p := &pending{ctx: ctx}
	return fn(func(step func(link) error) error { return m.do(p, step) })
}

// do runs step on the link. If it fails, the link is replaced and step runs
// once more, if that can be done before ctx ends.
//
// A request whose ctx has ended must not start acting on the lights, so its
// first step is refused. Once it has started, later steps run if the link is
// up, so that it isn't left half done.
func (m *linkManager) do(p *pending, step func(link) error) error {
	l, err := m.wait(p, !p.started)
	if err != nil {
		return err
	}
	p.started = true
	first := step(l)
	if first == nil {
		return nil
	}
	debugf("retrying on a new link: %v", first)
	m.discard(l)
	if l, err = m.wait(p, true); err != nil {
		return fmt.Errorf("%w: %w", errNoLink, first)
	}
	if err := step(l); err != nil {
		m.discard(l)
		return fmt.Errorf("%w: %w", errNoLink, err)
	}
	return nil
}
