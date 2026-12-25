package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tempConfig keeps a test away from the real config and server file.
func tempConfig(t *testing.T) {
	t.Helper()
	t.Setenv("AMARANCTL_CONFIG", filepath.Join(t.TempDir(), "config.json"))
}

func writePort(t *testing.T, addr net.Addr) {
	t.Helper()
	if err := writeServerFile(addr.(*net.TCPAddr).Port); err != nil {
		t.Fatal(err)
	}
}

// startServer serves h and records its port as the CLI will look for it.
func startServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	tempConfig(t)
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	writePort(t, s.Listener.Addr())
	return s
}

// brokenServer passes the health check and then drops every command.
func brokenServer(t *testing.T, sent *[]string) *httptest.Server {
	t.Helper()
	return startServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/health" {
			writeJSON(w, http.StatusOK, apiHealth{App: "amaranctl"})
			return
		}
		*sent = append(*sent, r.Method+" "+r.URL.Path)
		panic(http.ErrAbortHandler)
	}))
}

func TestServerPortDefault(t *testing.T) {
	tempConfig(t)
	if port, err := serverPort(); err != nil || port != 7420 {
		t.Errorf("no file: %d %v", port, err)
	}
	if err := writeServerFile(8123); err != nil {
		t.Fatal(err)
	}
	if port, err := serverPort(); err != nil || port != 8123 {
		t.Errorf("file: %d %v", port, err)
	}
}

func TestFindServer(t *testing.T) {
	s := startServer(t, testHandler(t, dialer()))
	base, running, err := findServer()
	if err != nil || !running || base != s.URL {
		t.Errorf("%q %v %v, want %q", base, running, err, s.URL)
	}
}

func TestFindServerStaleFile(t *testing.T) {
	tempConfig(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	writePort(t, l.Addr())
	l.Close()
	if _, running, err := findServer(); running || err != nil {
		t.Errorf("%v %v", running, err)
	}
}

func TestFindServerForeignProgram(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"404": http.NotFound,
		"json": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, apiHealth{App: "other"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			startServer(t, h)
			if _, running, err := findServer(); running || err != nil {
				t.Errorf("%v %v", running, err)
			}
		})
	}
}

// Something that listens but doesn't answer might be a server holding the
// light, so it is not safe to carry on without it.
func TestFindServerNoAnswer(t *testing.T) {
	startServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	path, _ := serverFile()
	if _, running, err := findServer(); running || err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("%v %v", running, err)
	}
}

// rawServer answers each connection with reply, then keeps it open.
func rawServer(t *testing.T, reply string) {
	t.Helper()
	tempConfig(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = conn.Write([]byte(reply))
				<-done
			}()
		}
	}()
	writePort(t, l.Addr())
}

// A program that doesn't speak HTTP can't be a server.
func TestFindServerNotHTTP(t *testing.T) {
	for name, reply := range map[string]string{
		"banner":     "SSH-2.0-OpenSSH_9.6\r\n",
		"no newline": "\x15\x03\x01",
		"bad status": "HTTP/1.1 what\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			rawServer(t, reply)
			if _, running, err := findServer(); running || err != nil {
				t.Errorf("%v %v", running, err)
			}
		})
	}
}

func TestFindServerTimeout(t *testing.T) {
	defer func(d time.Duration) { healthWait = d }(healthWait)
	healthWait = 20 * time.Millisecond
	for name, reply := range map[string]string{"nothing": "", "part": "HTTP/1.1 200 OK\r\n"} {
		t.Run(name, func(t *testing.T) {
			rawServer(t, reply)
			path, _ := serverFile()
			if _, running, err := findServer(); running || err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("%v %v", running, err)
			}
		})
	}
}

func TestForwardOutput(t *testing.T) {
	s := startServer(t, connectedHandler(t, newFakeLink(nil)))
	var out strings.Builder
	if err := forward(&out, s.URL, action{Name: "on"}); err != nil || out.String() != "all: on\n" {
		t.Errorf("%q %v", out.String(), err)
	}
}

func TestForwardValueAndTarget(t *testing.T) {
	s := startServer(t, connectedHandler(t, newFakeLink(map[uint16]int{2: 300})))
	var out strings.Builder
	err := forward(&out, s.URL, action{Name: "brightness", Value: "+10", Target: "c300d"})
	if err != nil || out.String() != "c300d: 40%\n" {
		t.Errorf("brightness: %q %v", out.String(), err)
	}
	out.Reset()
	err = forward(&out, s.URL, action{Name: "status", Target: "amaran 60x"})
	if !strings.HasPrefix(out.String(), "key-60x: ") || strings.Contains(out.String(), "c300d") {
		t.Errorf("status: %q %v", out.String(), err)
	}
}

func TestForwardError(t *testing.T) {
	defer func(d time.Duration) { replyWait = d }(replyWait)
	replyWait = time.Millisecond
	s := startServer(t, connectedHandler(t, newFakeLink(map[uint16]int{2: 300})))
	var out strings.Builder
	err := forward(&out, s.URL, action{Name: "status"})
	if err == nil || err.Error() != "no reply from key-60x" {
		t.Errorf("err %v", err)
	}
	lines := strings.Split(out.String(), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "c300d: on") || lines[1] != "key-60x: no reply" {
		t.Errorf("output %q", out.String())
	}
}

func TestForwardBadTarget(t *testing.T) {
	s := startServer(t, connectedHandler(t, newFakeLink(nil)))
	a := action{Name: "on", Target: "nope"}
	want := (&config{Lights: testLights, GroupAll: 0xC000}).validate(a)
	var out strings.Builder
	err := forward(&out, s.URL, a)
	if err == nil || err.Error() != want.Error() || out.Len() != 0 {
		t.Errorf("%q %v, want %v", out.String(), err, want)
	}
}

// Once sent, a command is never also run directly. There is no config here, so
// a direct run would fail by asking for setup.
func TestNoDirectRunAfterSending(t *testing.T) {
	var sent []string
	s := brokenServer(t, &sent)
	err := runAction(action{Name: "on"}, time.Millisecond)
	s.Close() // waits for the handler, so sent is safe to read
	if err == nil || strings.Contains(err.Error(), "setup") || !strings.Contains(err.Error(), "server") {
		t.Errorf("err %v", err)
	}
	if len(sent) != 1 || sent[0] != "POST /v1/on" {
		t.Errorf("sent %v", sent)
	}
}

func TestCommandsUseServer(t *testing.T) {
	for _, args := range [][]string{{"on"}, {"off"}, {"toggle"}, {"status"}, {"brightness", "40"}} {
		t.Run(args[0], func(t *testing.T) {
			var sent []string
			s := brokenServer(t, &sent)
			err := run(args[0], args[1:], time.Millisecond)
			s.Close()
			if err == nil || len(sent) != 1 || !strings.HasSuffix(sent[0], " /v1/"+args[0]) {
				t.Errorf("%v %v", sent, err)
			}
		})
	}
}

func TestSetupRefusedWhileRunning(t *testing.T) {
	startServer(t, testHandler(t, dialer()))
	// a missing database, so that only the refusal can mention a server
	err := cmdSetup([]string{"--db", filepath.Join(t.TempDir(), "amaran.db")})
	if err == nil || !strings.Contains(err.Error(), "server is running") {
		t.Errorf("err %v", err)
	}
}
