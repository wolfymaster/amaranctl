package main

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestWithTimeoutLateResult(t *testing.T) {
	release := make(chan struct{})
	got := make(chan int, 1)
	_, err := withTimeoutLate(time.Millisecond,
		func() (int, error) { <-release; return 7, nil },
		func(v int) { got <- v })
	if err == nil {
		t.Fatal("no timeout")
	}
	close(release)
	select {
	case v := <-got:
		if v != 7 {
			t.Errorf("late %d", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("late result never handed over")
	}
}

// Only a result that arrives late and succeeded needs cleaning up.
func TestWithTimeoutNoLateCall(t *testing.T) {
	var calls atomic.Int32
	late := func(int) { calls.Add(1) }
	if v, err := withTimeoutLate(time.Second, func() (int, error) { return 7, nil }, late); v != 7 || err != nil {
		t.Errorf("%d %v", v, err)
	}
	release, returned := make(chan struct{}), make(chan struct{})
	_, err := withTimeoutLate(time.Millisecond, func() (int, error) {
		defer close(returned)
		<-release
		return 0, errors.New("failed")
	}, late)
	if err == nil {
		t.Error("no timeout")
	}
	close(release)
	<-returned
	time.Sleep(20 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Errorf("late called %d times", n)
	}
}

func TestStopScanAfter(t *testing.T) {
	for name, tc := range map[string]struct {
		found   bool
		timeout time.Duration
	}{
		"timeout": {false, time.Millisecond},
		"found":   {true, time.Hour},
	} {
		found, stopped := make(chan struct{}, 1), make(chan struct{})
		if tc.found {
			found <- struct{}{}
		}
		cancel := stopScanAfter(found, tc.timeout, time.Millisecond, func() { close(stopped) })
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: not stopped", name)
		}
		cancel()
	}
}

// A scan that ended on its own must not stop the next one.
func TestStopScanAfterCancelled(t *testing.T) {
	for _, found := range []bool{false, true} {
		var stops atomic.Int32
		ch := make(chan struct{}, 1)
		if found {
			ch <- struct{}{}
		}
		cancel := stopScanAfter(ch, 50*time.Millisecond, time.Hour, func() { stops.Add(1) })
		if found {
			time.Sleep(10 * time.Millisecond) // into the grace wait
		}
		cancel()
		time.Sleep(80 * time.Millisecond)
		if n := stops.Load(); n != 0 {
			t.Errorf("found %v: stopped %d times", found, n)
		}
	}
}

func TestWithTimeoutPanic(t *testing.T) {
	_, err := withTimeout(time.Second, func() (int, error) { panic("nil operation") })
	if !errors.Is(err, errLinkDropped) {
		t.Errorf("err %v", err)
	}
}
