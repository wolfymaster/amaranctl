package main

import (
	"fmt"
	"time"
)

// withTimeout runs fn, giving up on it after d. A panic in fn is an error. fn
// may still be running after a timeout.
func withTimeout[T any](d time.Duration, fn func() (T, error)) (T, error) {
	return withTimeoutLate(d, fn, nil)
}

// bounded is withTimeout for calls that only return an error.
func bounded(d time.Duration, fn func() error) error {
	_, err := withTimeout(d, func() (struct{}, error) { return struct{}{}, fn() })
	return err
}

// noPanic runs fn, turning a panic into errLinkDropped. The Bluetooth library
// dereferences nil when Windows refuses a call on a connection that is going
// away.
func noPanic[T any](fn func() (T, error)) (v T, err error) {
	defer func() {
		if r := recover(); r != nil {
			debugf("recovered: %v", r)
			err = errLinkDropped
		}
	}()
	return fn()
}

// withTimeoutLate is withTimeout for results that hold something: one that
// succeeds after d is passed to late so that it can be released.
func withTimeoutLate[T any](d time.Duration, fn func() (T, error), late func(T)) (T, error) {
	type res struct {
		v   T
		err error
	}
	ch := make(chan res, 1)
	go func() { v, err := noPanic(fn); ch <- res{v, err} }()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-time.After(d):
		if late != nil {
			go func() {
				if r := <-ch; r.err == nil {
					_, _ = noPanic(func() (struct{}, error) { late(r.v); return struct{}{}, nil })
				}
			}()
		}
		var zero T
		return zero, fmt.Errorf("timed out after %s", d)
	}
}

// stopScanAfter calls stop once timeout has passed, or grace after found. The
// returned cancel must be called when the scan is over: once it returns, stop
// will not be called, so it can't cut a later scan short.
func stopScanAfter(found <-chan struct{}, timeout, grace time.Duration, stop func()) (cancel func()) {
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		wait := time.After(timeout)
		select {
		case <-done:
			return
		case <-found:
			wait = time.After(grace)
			select {
			case <-done:
				return
			case <-wait:
			}
		case <-wait:
		}
		stop()
	}()
	return func() {
		close(done)
		<-exited
	}
}
