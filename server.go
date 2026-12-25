package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"time"
)

// linkWait is how long a request has, from arrival, to start acting on the
// lights.
var linkWait = 10 * time.Second

const maxBody = 4 << 10

type apiRequest struct {
	Target string `json:"target"`
	Value  string `json:"value"`
}

type apiResponse struct {
	Lights []apiLight `json:"lights"`
	Output string     `json:"output"`
	Error  string     `json:"error,omitempty"`
}

// apiLight is one light and whatever is known of its state.
type apiLight struct {
	Key        string   `json:"key"`
	Name       string   `json:"name"`
	On         *bool    `json:"on,omitempty"`
	Brightness *float64 `json:"brightness,omitempty"` // percent
	Kelvin     *int     `json:"kelvin,omitempty"`
	GM         *int     `json:"gm,omitempty"`
	Hue        *int     `json:"hue,omitempty"`
	Sat        *int     `json:"sat,omitempty"`

	addr uint16
}

type apiHealth struct {
	App       string `json:"app"`
	Connected bool   `json:"connected"`
}

type server struct {
	c *config
	m *linkManager
}

// newHandler serves the HTTP API, running actions over m's link.
func newHandler(c *config, m *linkManager) http.Handler {
	s := &server{c, m}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, apiHealth{App: "amaranctl", Connected: m.connected()})
	})
	mux.HandleFunc("GET /v1/status", s.action("status"))
	for _, name := range []string{"on", "off", "toggle", "brightness"} {
		mux.HandleFunc("POST /v1/"+name, s.action(name))
	}
	return localOnly(mux)
}

// localOnly keeps web pages from controlling the lights: browsers send Origin
// across sites, a DNS-rebound page has a foreign Host, and a page can't post
// JSON across sites without being allowed to.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host // no port
		}
		if _, ok := r.Header["Origin"]; ok || host != "127.0.0.1" && host != "localhost" {
			writeError(w, http.StatusForbidden, "only local programs may use this server")
			return
		}
		if r.Method == http.MethodPost {
			if t, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || t != "application/json" {
				writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// action handles the requests for one light command.
func (s *server) action(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), linkWait)
		defer cancel()

		a := action{Name: name}
		if r.Method == http.MethodPost {
			req, err := decodeRequest(http.MaxBytesReader(w, r.Body, maxBody))
			if err != nil {
				writeError(w, http.StatusBadRequest, "bad JSON: "+err.Error())
				return
			}
			a.Target, a.Value = req.Target, req.Value
		} else {
			a.Target = r.URL.Query().Get("target")
		}
		if err := s.c.validate(a); err != nil {
			msg := err.Error()
			if errors.Is(err, errBrightnessUsage) { // that one is about the command line
				msg = "brightness needs a value: 0-100, +N or -N"
			}
			writeError(w, http.StatusBadRequest, msg)
			return
		}

		lights := s.targeted(a.Target)
		var out bytes.Buffer
		err := s.m.request(ctx, func(do stepFunc) error {
			query := func(addrs []uint16) (states map[uint16]lightState, err error) {
				err = do(func(l link) error {
					states, err = queryOn(l, addrs)
					recordRead(lights, states)
					if err == nil {
						s.m.heard(l, len(states), len(addrs) == len(s.c.Lights))
					}
					return err
				})
				return states, err
			}
			send := func(cmds []command) error {
				err := do(func(l link) error { return sendOn(l, cmds) })
				if err == nil {
					recordSent(lights, s.c.GroupAll, cmds)
				}
				return err
			}
			return s.c.execute(&out, a, query, send)
		})

		resp := apiResponse{Lights: lights, Output: out.String()}
		code := http.StatusOK
		if err != nil {
			resp.Error = err.Error()
			code = http.StatusBadGateway
			if errors.Is(err, errNoLink) || errors.Is(err, errBusy) {
				code = http.StatusServiceUnavailable
			}
		}
		writeJSON(w, code, resp)
	}
}

// decodeRequest reads exactly one JSON object. It is strict because a
// misunderstood target would otherwise mean every light.
func decodeRequest(body io.Reader) (apiRequest, error) {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	var req *apiRequest // stays nil for null
	if err := dec.Decode(&req); err != nil {
		return apiRequest{}, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return apiRequest{}, errors.New("unexpected data after the object")
	}
	if req == nil {
		return apiRequest{}, errors.New("expected an object, got null")
	}
	return *req, nil
}

// targeted lists the lights a valid target names, with no state yet.
func (s *server) targeted(target string) []apiLight {
	out := []apiLight{}
	// The only error left for a valid target is that no lights are
	// configured, which on, off and absolute brightness allow.
	lights, _ := s.c.targetLights(target)
	for _, l := range lights {
		out = append(out, apiLight{Key: l.Key, Name: l.Name, addr: l.Address})
	}
	return out
}

// recordRead notes the states the lights reported.
func recordRead(lights []apiLight, states map[uint16]lightState) {
	for i := range lights {
		st, ok := states[lights[i].addr]
		if !ok || st.Unknown {
			continue
		}
		l := &lights[i]
		brightness := float64(st.Intensity) / 10
		l.On, l.Brightness = &st.On, &brightness
		if st.HSI {
			l.Hue, l.Sat, l.Kelvin, l.GM = &st.Hue, &st.Sat, nil, nil
		} else {
			l.Kelvin, l.GM, l.Hue, l.Sat = &st.Kelvin, &st.GM, nil, nil
		}
	}
}

// recordSent overlays what was sent on what is known of each light.
func recordSent(lights []apiLight, groupAll uint16, cmds []command) {
	for _, cmd := range cmds {
		for i := range lights {
			if cmd.dst != groupAll && cmd.dst != lights[i].addr {
				continue
			}
			switch p := cmd.params; p[9] {
			case 0x8C: // telinkOnOff
				on := p[8] == 1
				lights[i].On = &on
			case 0x8F: // telinkBrightness
				brightness := float64(int(p[8])<<2|int(p[7])>>6) / 10
				lights[i].Brightness = &brightness
			}
		}
	}
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, apiResponse{Lights: []apiLight{}, Error: msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		debugf("reply: %v", err)
	}
}
