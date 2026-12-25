package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testHandler serves the test lights over a manager using dial.
func testHandler(t *testing.T, dial dialFunc) http.Handler {
	t.Helper()
	return newHandler(&config{Lights: testLights, GroupAll: 0xC000}, startManager(t, dial))
}

// connectedHandler is testHandler once its link to the fake lights is up.
func connectedHandler(t *testing.T, fake *fakeLink) http.Handler {
	t.Helper()
	m := startManager(t, dialer(fake))
	waitFor(t, "link", m.connected)
	return newHandler(&config{Lights: testLights, GroupAll: 0xC000}, m)
}

func apiReq(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:7420"
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func serve(t *testing.T, h http.Handler, r *http.Request) (int, apiResponse) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var got apiResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("%v: %q", err, w.Body.String())
	}
	return w.Code, got
}

func isOn(l apiLight, want bool) bool { return l.On != nil && *l.On == want }

func TestHealth(t *testing.T) {
	h := connectedHandler(t, newFakeLink(nil))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, apiReq("GET", "/v1/health", ""))
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"app":"amaranctl","connected":true}` {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestOn(t *testing.T) {
	h := connectedHandler(t, newFakeLink(nil))
	code, got := serve(t, h, apiReq("POST", "/v1/on", `{}`))
	if code != 200 || got.Output != "all: on\n" || got.Error != "" {
		t.Errorf("%d %+v", code, got)
	}
	if len(got.Lights) != 2 || !isOn(got.Lights[0], true) || !isOn(got.Lights[1], true) {
		t.Errorf("lights %+v", got.Lights)
	}
}

func TestToggleRequest(t *testing.T) {
	h := connectedHandler(t, newFakeLink(map[uint16]int{2: 300}))
	code, got := serve(t, h, apiReq("POST", "/v1/toggle", `{"target":"c300d"}`))
	if code != 200 || got.Output != "c300d: off\n" {
		t.Errorf("%d %+v", code, got)
	}
	if len(got.Lights) != 1 || !isOn(got.Lights[0], false) {
		t.Errorf("lights %+v", got.Lights)
	}
}

func TestBrightnessRequest(t *testing.T) {
	h := connectedHandler(t, newFakeLink(map[uint16]int{2: 300}))
	code, got := serve(t, h, apiReq("POST", "/v1/brightness", `{"value":"+10","target":"c300d"}`))
	if code != 200 || got.Output != "c300d: 40%\n" || len(got.Lights) != 1 {
		t.Fatalf("%d %+v", code, got)
	}
	l := got.Lights[0]
	if !isOn(l, true) || l.Brightness == nil || *l.Brightness != 40 || l.Kelvin == nil || l.GM == nil || l.Hue != nil || l.Sat != nil {
		t.Errorf("light %+v", l)
	}
}

func TestStatusSilentLight(t *testing.T) {
	defer func(d time.Duration) { replyWait = d }(replyWait)
	replyWait = time.Millisecond
	h := connectedHandler(t, newFakeLink(map[uint16]int{2: 300}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, apiReq("GET", "/v1/status", ""))
	var got apiResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if w.Code != 502 || got.Error != "no reply from key-60x" || len(got.Lights) != 2 {
		t.Fatalf("%d %+v", w.Code, got)
	}
	if !isOn(got.Lights[0], true) || got.Lights[1].On != nil {
		t.Errorf("lights %+v", got.Lights)
	}
	if !strings.Contains(w.Body.String(), `{"key":"key-60x","name":"amaran 60x"}`) {
		t.Errorf("silent light has more than key and name: %s", w.Body)
	}
}

func TestStatusTarget(t *testing.T) {
	h := connectedHandler(t, newFakeLink(map[uint16]int{2: 300}))
	code, got := serve(t, h, apiReq("GET", "/v1/status?target=c300d", ""))
	if code != 200 || len(got.Lights) != 1 || got.Lights[0].Key != "c300d" {
		t.Errorf("%d %+v", code, got)
	}
}

// A state that was never sent is not reported.
func TestSendFails(t *testing.T) {
	first, second := newFakeLink(nil), newFakeLink(nil)
	first.failSend, second.failSend = true, true
	h := testHandler(t, dialer(first, second))
	code, got := serve(t, h, apiReq("POST", "/v1/on", `{}`))
	if code != 503 || got.Output != "" || got.Error == "" || len(got.Lights) != 2 {
		t.Fatalf("%d %+v", code, got)
	}
	if got.Lights[0].On != nil || got.Lights[1].On != nil {
		t.Errorf("lights %+v", got.Lights)
	}
}

func TestBrowserRequestsRejected(t *testing.T) {
	light := newFakeLink(nil)
	h := connectedHandler(t, light)
	for name, tc := range map[string]struct {
		change func(*http.Request)
		code   int
	}{
		"origin": {func(r *http.Request) { r.Header.Set("Origin", "http://x.example") }, 403},
		"host":   {func(r *http.Request) { r.Host = "evil.example" }, 403},
		"text":   {func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, 415},
	} {
		r := apiReq("POST", "/v1/on", `{}`)
		tc.change(r)
		if code, got := serve(t, h, r); code != tc.code || got.Error == "" {
			t.Errorf("%s: %d %+v", name, code, got)
		}
	}
	if n := light.sentCount(); n != 0 {
		t.Errorf("sent %d", n)
	}
}

func TestLocalhostAllowed(t *testing.T) {
	h := connectedHandler(t, newFakeLink(nil))
	r := apiReq("POST", "/v1/off", `{}`)
	r.Host = "localhost:7420"
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	if code, got := serve(t, h, r); code != 200 || got.Output != "all: off\n" {
		t.Errorf("%d %+v", code, got)
	}
}

func TestBadRequestWhileDisconnected(t *testing.T) {
	defer func(d time.Duration) { linkWait = d }(linkWait)
	linkWait = 5 * time.Second
	h := testHandler(t, dialer())
	for name, tc := range map[string]struct{ path, body, err string }{
		"target":   {"/v1/on", `{"target":"nope"}`, "no light matches"},
		"value":    {"/v1/brightness", `{"value":"150"}`, "brightness must be"},
		"no value": {"/v1/brightness", `{}`, "brightness needs a value"},
		"body":     {"/v1/on", `{`, "bad JSON"},
		"trailing": {"/v1/on", `{}{}`, "bad JSON"},
		"unknown":  {"/v1/on", `{"targt":"c300d"}`, "bad JSON"},
		"null":     {"/v1/on", `null`, "bad JSON"},
		"too big":  {"/v1/on", `{"target":"` + strings.Repeat(" ", 4096) + `"}`, "bad JSON"},
	} {
		start := time.Now()
		code, got := serve(t, h, apiReq("POST", tc.path, tc.body))
		if code != 400 || !strings.Contains(got.Error, tc.err) || strings.Contains(got.Error, "usage:") {
			t.Errorf("%s: %d %q", name, code, got.Error)
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("%s: took %v", name, d)
		}
	}
}

// A body that doesn't say what it means must not act on every light.
func TestBadBodySendsNothing(t *testing.T) {
	light := newFakeLink(nil)
	h := connectedHandler(t, light)
	for _, body := range []string{`{"targt":"c300d"}`, `null`, `{}{}`, `{} x`, ``} {
		if code, got := serve(t, h, apiReq("POST", "/v1/on", body)); code != 400 {
			t.Errorf("%q: %d %+v", body, code, got)
		}
	}
	if n := light.sentCount(); n != 0 {
		t.Errorf("sent %d", n)
	}
}

func TestNoLink(t *testing.T) {
	defer func(d time.Duration) { linkWait = d }(linkWait)
	linkWait = 50 * time.Millisecond
	h := testHandler(t, dialer())
	code, got := serve(t, h, apiReq("POST", "/v1/on", `{}`))
	if code != 503 || !strings.Contains(got.Error, "still connecting") {
		t.Errorf("%d %+v", code, got)
	}
}

// A link nothing answers on is replaced, unless another light has answered on
// it and may still be reachable. The silent request itself isn't repeated.
func TestSilentLink(t *testing.T) {
	defer func(d time.Duration) { replyWait = d }(replyWait)
	replyWait = time.Millisecond
	status := func(target string) *http.Request { return apiReq("GET", "/v1/status?target="+target, "") }
	for name, tc := range map[string]struct {
		levels map[uint16]int
		before string // a light asked first
		req    *http.Request
		sent   int
		keep   bool
	}{
		"all silent":            {nil, "", status(""), 2 * queryRounds, false},
		"toggle":                {nil, "", apiReq("POST", "/v1/toggle", `{}`), 2 * queryRounds, false},
		"step":                  {nil, "", apiReq("POST", "/v1/brightness", `{"value":"+10"}`), 2 * queryRounds, false},
		"one, nothing heard":    {nil, "", status("60x"), queryRounds, false},
		"one, another answered": {map[uint16]int{2: 300}, "c300d", status("60x"), 1 + queryRounds, true},
		"some answered":         {map[uint16]int{2: 300}, "", status(""), 1 + queryRounds, true},
	} {
		t.Run(name, func(t *testing.T) {
			first, second := newFakeLink(tc.levels), newFakeLink(nil)
			m := startManager(t, dialer(first, second))
			waitFor(t, "link", m.connected)
			h := newHandler(&config{Lights: testLights, GroupAll: 0xC000}, m)
			if tc.before != "" {
				if code, got := serve(t, h, status(tc.before)); code != 200 {
					t.Fatalf("%d %+v", code, got)
				}
			}
			code, got := serve(t, h, tc.req)
			if code != 502 || !strings.HasPrefix(got.Error, "no reply from ") {
				t.Errorf("%d %+v", code, got)
			}
			if first.isClosed() == tc.keep {
				t.Errorf("closed %v", first.isClosed())
			}
			waitFor(t, "link", m.connected)
			if first.sentCount() != tc.sent || second.sentCount() != 0 {
				t.Errorf("sent %d then %d", first.sentCount(), second.sentCount())
			}
		})
	}
}

// Every light going quiet on a link that used to work means the link is bad.
func TestLinkGoesSilent(t *testing.T) {
	defer func(d time.Duration) { replyWait = d }(replyWait)
	replyWait = time.Millisecond
	first := newFakeLink(map[uint16]int{2: 300, 3: 300})
	h := connectedHandler(t, first)
	if code, got := serve(t, h, apiReq("GET", "/v1/status", "")); code != 200 {
		t.Fatalf("%d %+v", code, got)
	}
	first.mu.Lock()
	first.levels = nil
	first.mu.Unlock()
	if code, _ := serve(t, h, apiReq("GET", "/v1/status", "")); code != 502 || !first.isClosed() {
		t.Errorf("%d closed %v", code, first.isClosed())
	}
}

// Having answered on an earlier link says nothing about the present one.
func TestSilentLinkAfterReconnect(t *testing.T) {
	defer func(d time.Duration) { replyWait = d }(replyWait)
	replyWait = time.Millisecond
	first, second := newFakeLink(map[uint16]int{2: 300}), newFakeLink(nil)
	m := startManager(t, dialer(first, second))
	waitFor(t, "link", m.connected)
	h := newHandler(&config{Lights: testLights, GroupAll: 0xC000}, m)
	if code, got := serve(t, h, apiReq("GET", "/v1/status?target=c300d", "")); code != 200 {
		t.Fatalf("%d %+v", code, got)
	}
	first.kill()
	waitFor(t, "second link", func() bool { return first.isClosed() && m.connected() })
	if code, _ := serve(t, h, apiReq("GET", "/v1/status?target=60x", "")); code != 502 || !second.isClosed() {
		t.Errorf("%d closed %v", code, second.isClosed())
	}
}
