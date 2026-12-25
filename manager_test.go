package main

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var errNoFixture = errors.New("no fixture")

// dialer returns the links in order and then errors. A link must have been
// closed before the next one is dialled.
func dialer(links ...*fakeLink) dialFunc {
	var mu sync.Mutex
	n := 0
	return func() (link, error) {
		mu.Lock()
		defer mu.Unlock()
		if n > 0 && !links[n-1].isClosed() {
			return nil, errors.New("dialled with the old link still open")
		}
		if n == len(links) {
			return nil, errNoFixture
		}
		n++
		return links[n-1], nil
	}
}

func (f *fakeLink) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeLink) kill() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dead = true
}

func (f *fakeLink) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// startManager runs a manager until the test ends.
func startManager(t *testing.T, dial dialFunc) *linkManager {
	t.Helper()
	m := newLinkManager(dial)
	m.backoff = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return m
}

func within(d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	_ = cancel // released when the deadline passes
	return ctx
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out waiting for " + what)
		}
	}
}

var oneCommand = []command{{2, telinkOnOff(true)}}

func sendOne(do stepFunc) error {
	return do(func(l link) error { return sendOn(l, oneCommand) })
}

func TestRequestRetriesOnceOnDrop(t *testing.T) {
	first, second := newFakeLink(nil), newFakeLink(nil)
	first.failSend = true
	m := startManager(t, dialer(first, second))
	if err := m.request(within(5*time.Second), sendOne); err != nil {
		t.Fatal(err)
	}
	if !first.isClosed() || second.sentCount() == 0 {
		t.Errorf("closed %v sent %d", first.isClosed(), second.sentCount())
	}
}

func TestRequestGivesUpAfterSecondDrop(t *testing.T) {
	first, second, good := newFakeLink(nil), newFakeLink(nil), newFakeLink(nil)
	first.failSend, second.failSend = true, true
	m := startManager(t, dialer(first, second, good))
	err := m.request(within(5*time.Second), sendOne)
	if !errors.Is(err, errNoLink) || !errors.Is(err, errLinkDropped) {
		t.Errorf("err %v", err)
	}
	waitFor(t, "third link", m.connected)
	if n := good.sentCount(); n != 0 {
		t.Errorf("sent %d after giving up", n)
	}
}

func TestRequestNotAppliedAfterDeadline(t *testing.T) {
	light := newFakeLink(nil)
	var up atomic.Bool
	m := startManager(t, func() (link, error) {
		if !up.Load() {
			return nil, errNoFixture
		}
		return light, nil
	})
	start := time.Now()
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := m.request(within(50*time.Millisecond), func(do stepFunc) error {
				return do(func(l link) error {
					t.Error("step ran")
					return sendOn(l, oneCommand)
				})
			})
			if !errors.Is(err, errNoLink) && !errors.Is(err, errBusy) {
				t.Errorf("err %v", err)
			}
		}()
	}
	wg.Wait()
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v", d)
	}
	up.Store(true)
	waitFor(t, "link", m.connected)
	if n := light.sentCount(); n != 0 {
		t.Errorf("sent %d late", n)
	}
}

// A request that runs out of time between steps doesn't go on to the next.
func TestNoStepAfterDeadline(t *testing.T) {
	light := newFakeLink(nil)
	m := startManager(t, dialer(light))
	waitFor(t, "link", m.connected)
	ctx, cancel := context.WithCancel(context.Background())
	err := m.request(ctx, func(do stepFunc) error {
		cancel()
		return sendOne(do)
	})
	if !errors.Is(err, errBusy) || light.sentCount() != 0 {
		t.Errorf("err %v sent %d", err, light.sentCount())
	}
}

func TestExpiredRequestNeverStarts(t *testing.T) {
	m := startManager(t, dialer(newFakeLink(nil)))
	waitFor(t, "link", m.connected)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 50 {
		err := m.request(ctx, func(stepFunc) error {
			t.Error("fn ran")
			return nil
		})
		if !errors.Is(err, errBusy) {
			t.Fatalf("err %v", err)
		}
	}
}

// Requests behind a slow one are turned away as busy, or run in the order
// they arrived.
func TestTurnOrder(t *testing.T) {
	m := startManager(t, dialer(newFakeLink(nil)))
	waitFor(t, "link", m.connected)
	holding, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	var order []int // appended only while holding the turn
	request := func(ctx context.Context, fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := m.request(ctx, func(stepFunc) error { fn(); return nil }); err != nil {
				t.Error(err)
			}
		}()
	}
	request(within(5*time.Second), func() { close(holding); <-release })
	<-holding
	for i := range 5 {
		request(within(5*time.Second), func() { order = append(order, i) })
		time.Sleep(10 * time.Millisecond) // let it join the queue
	}
	err := m.request(within(10*time.Millisecond), func(stepFunc) error { return nil })
	if !errors.Is(err, errBusy) {
		t.Errorf("err %v", err)
	}
	close(release)
	wg.Wait()
	for i, got := range order {
		if got != i {
			t.Fatalf("order %v", order)
		}
	}
}

func TestManagerKeepsRetrying(t *testing.T) {
	var tries atomic.Int32
	light := newFakeLink(nil)
	m := newLinkManager(func() (link, error) {
		if tries.Add(1) <= 20 {
			return nil, errNoFixture
		}
		return light, nil
	})
	m.backoff, m.maxBackoff = time.Millisecond, 2*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.run(ctx); close(done) }()
	waitFor(t, "link", m.connected)
	cancel()
	<-done
	if !light.isClosed() || m.connected() {
		t.Errorf("closed %v connected %v", light.isClosed(), m.connected())
	}
}

func TestIdleDropReconnects(t *testing.T) {
	first, second := newFakeLink(nil), newFakeLink(nil)
	m := startManager(t, dialer(first, second))
	waitFor(t, "first link", m.connected)
	first.kill()
	waitFor(t, "second link", func() bool { return first.isClosed() && m.connected() })
}

// Stopping waits for the step in progress before closing the link, and lets
// nothing else run.
func TestStopClosesAfterStep(t *testing.T) {
	light := newFakeLink(nil)
	m := newLinkManager(dialer(light))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.run(ctx); close(done) }()
	err := m.request(within(5*time.Second), func(do stepFunc) error {
		if err := do(func(link) error {
			cancel()
			time.Sleep(20 * time.Millisecond)
			if light.isClosed() {
				t.Error("closed during a step")
			}
			return nil
		}); err != nil {
			return err
		}
		return sendOne(do)
	})
	<-done
	if !errors.Is(err, errNoLink) || !light.isClosed() || light.sentCount() != 0 {
		t.Errorf("err %v closed %v sent %d", err, light.isClosed(), light.sentCount())
	}
}

func TestConcurrentStepsAccumulate(t *testing.T) {
	light := newFakeLink(map[uint16]int{2: 100})
	m := startManager(t, dialer(light))
	c := &config{Lights: testLights[:1], GroupAll: 0xC000}
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := m.request(within(5*time.Second), func(do stepFunc) error {
				return c.execute(io.Discard, action{Name: "brightness", Value: "+10"},
					func(a []uint16) (s map[uint16]lightState, err error) {
						err = do(func(l link) error { s, err = queryOn(l, a); return err })
						return s, err
					},
					func(cmds []command) error {
						return do(func(l link) error { return sendOn(l, cmds) })
					})
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if light.levels[2] != 400 {
		t.Errorf("level %d", light.levels[2])
	}
}
