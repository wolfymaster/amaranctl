package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// syncBuffer is a bytes.Buffer that can be written and read concurrently.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestServePortTaken(t *testing.T) {
	t.Setenv("AMARANCTL_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	// no config exists, so a config error here would mean the port wasn't taken first
	err = cmdServe([]string{"--port", port}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "listen") {
		t.Errorf("err %v", err)
	}
}

// running is a serveOn under test.
type running struct {
	l    net.Listener
	out  *syncBuffer
	errs *syncBuffer
	stop context.CancelFunc
	done chan error
}

func startServe(t *testing.T, dial dialFunc) running {
	t.Helper()
	tempConfig(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := running{l, &syncBuffer{}, &syncBuffer{}, cancel, make(chan error, 1)}
	c := &config{Lights: testLights, GroupAll: 0xC000}
	finished := make(chan struct{})
	go func() {
		r.done <- serveOn(ctx, l, c, dial, r.out, r.errs)
		close(finished)
	}()
	t.Cleanup(func() { cancel(); <-finished })
	return r
}

func (r running) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not return")
		return nil
	}
}

func TestServe(t *testing.T) {
	light := newFakeLink(nil)
	r := startServe(t, dialer(light))
	waitFor(t, "link line", func() bool { return strings.Contains(r.out.String(), "connected to the lights") })

	base, up, err := findServer() // through server.json, as the CLI does
	if err != nil || !up || base != "http://"+r.l.Addr().String() {
		t.Fatalf("base %q up %v err %v", base, up, err)
	}
	var reply bytes.Buffer
	if err := forward(&reply, base, action{Name: "on"}); err != nil || reply.String() != "all: on\n" {
		t.Errorf("%q %v", reply.String(), err)
	}

	r.stop()
	if err := r.wait(t); err != nil {
		t.Error(err)
	}
	if !light.isClosed() {
		t.Error("link left open")
	}
	want := "listening on " + base + "\nconnected to the lights\ndisconnected from the lights\n"
	if got := r.out.String(); got != want {
		t.Errorf("output %q, want %q", got, want)
	}
}

func TestServeReportsDrop(t *testing.T) {
	first, second := newFakeLink(nil), newFakeLink(nil)
	r := startServe(t, dialer(first, second))
	waitFor(t, "link line", func() bool { return strings.Contains(r.out.String(), "connected") })
	first.kill()
	waitFor(t, "reconnect", func() bool {
		return strings.HasSuffix(r.out.String(), "\nconnected to the lights\ndisconnected from the lights\nconnected to the lights\n")
	})
}

func TestServeListenerFails(t *testing.T) {
	light := newFakeLink(nil)
	r := startServe(t, dialer(light))
	waitFor(t, "link line", func() bool { return strings.Contains(r.out.String(), "connected") })
	r.l.Close()
	if err := r.wait(t); err == nil {
		t.Error("no error")
	}
	if !light.isClosed() {
		t.Error("link left open")
	}
}

// Stopping must not wait for a long scan or connect.
func TestServeStopDuringDial(t *testing.T) {
	defer func(d time.Duration) { shutdownWait = d }(shutdownWait)
	shutdownWait = 20 * time.Millisecond
	dialling, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r := startServe(t, func() (link, error) {
		once.Do(func() { close(dialling) })
		<-release
		return nil, errNoFixture
	})
	defer close(release)
	<-dialling
	r.stop()
	if err := r.wait(t); err != nil {
		t.Error(err)
	}
}

// Two servers would reserve sequence numbers from the same config.
func TestServeRefusesSecondServer(t *testing.T) {
	startServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, apiHealth{App: "amaranctl"})
	}))
	// no config exists, so a config error here would mean nothing was probed
	err := cmdServe([]string{"--port", "0"}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("err %v", err)
	}
}

// server.json naming the port just bound must not make serve probe itself.
func TestRefuseSecondServerOwnPort(t *testing.T) {
	tempConfig(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	writePort(t, l.Addr())
	if err := refuseSecondServer(l.Addr().(*net.TCPAddr).Port); err != nil {
		t.Error(err)
	}
}

// Without -v, the first failure to connect is shown, and the first after each
// drop, but not every retry.
func TestServeReportsConnectFailureOnce(t *testing.T) {
	light := newFakeLink(nil)
	var tries atomic.Int32
	r := startServe(t, func() (link, error) {
		if tries.Add(1) == 3 {
			return light, nil
		}
		return nil, errNoFixture
	})
	failures := func() int { return strings.Count(r.errs.String(), errNoFixture.Error()) }
	request := func() { // cuts the backoff short
		_, _ = http.Post("http://"+r.l.Addr().String()+"/v1/on", "application/json", strings.NewReader("{}"))
	}
	waitFor(t, "first failure", func() bool { return failures() == 1 })
	request()
	waitFor(t, "link", func() bool { return strings.Contains(r.out.String(), "connected to the lights") })
	if n := failures(); n != 1 || tries.Load() != 3 {
		t.Errorf("%d failures shown after %d tries: %q", n, tries.Load(), r.errs.String())
	}
	if !strings.Contains(r.errs.String(), "amaran Desktop") {
		t.Errorf("no hint: %q", r.errs.String())
	}
	light.kill()
	waitFor(t, "failure after the drop", func() bool { return failures() == 2 })
}
