package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// defaultPort is where `serve` listens unless told otherwise.
const defaultPort = 7420

const (
	dialWait    = 500 * time.Millisecond
	healthWait  = 2 * time.Second
	forwardWait = 60 * time.Second
)

// serverInfo is what server.json holds.
type serverInfo struct {
	Port int `json:"port"`
}

// serverFile is where a server records its port, next to the config.
func serverFile() (string, error) {
	p, err := configPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(p), "server.json"), nil
}

func writeServerFile(port int) error {
	path, err := serverFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(serverInfo{port})
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

// serverPort is the port in server.json, or the default if there is no usable
// one there.
func serverPort() (int, error) {
	path, err := serverFile()
	if err != nil {
		return 0, err
	}
	var info serverInfo
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &info) != nil || info.Port < 1 || info.Port > 65535 {
		return defaultPort, nil
	}
	return info.Port, nil
}

// httpClient makes one connection per request, so a request that was sent is
// never quietly sent again.
func httpClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{DisableKeepAlives: true}}
}

// findServer looks for a running server. Nothing listening, or some other
// program, means there is none. A listener that doesn't answer is an error,
// as it may be a server that holds the light.
func findServer() (base string, running bool, err error) {
	port, err := serverPort()
	if err != nil {
		return "", false, err
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, dialWait)
	if err != nil {
		debugf("no server: %v", err)
		return "", false, nil
	}
	conn.Close()

	base = "http://" + addr
	resp, err := httpClient(healthWait).Get(base + "/v1/health")
	if err != nil {
		return "", false, fmt.Errorf("no answer from the server on port %d: %w", port, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return "", false, fmt.Errorf("no answer from the server on port %d: %w", port, err)
	}
	var health apiHealth
	if json.Unmarshal(b, &health) != nil || health.App != "amaranctl" {
		debugf("port %d belongs to another program", port)
		return "", false, nil
	}
	return base, true, nil
}

// forward has the server at base carry out a, writing what the user should see
// to w.
func forward(w io.Writer, base string, a action) error {
	client := httpClient(forwardWait)
	var resp *http.Response
	var err error
	if a.Name == "status" {
		resp, err = client.Get(base + "/v1/status?" + url.Values{"target": {a.Target}}.Encode())
	} else {
		body, _ := json.Marshal(apiRequest{Target: a.Target, Value: a.Value})
		resp, err = client.Post(base+"/v1/"+a.Name, "application/json", bytes.NewReader(body))
	}
	if err != nil {
		return fmt.Errorf("no reply from the server: %w", err)
	}
	defer resp.Body.Close()

	var reply apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return fmt.Errorf("bad reply from the server (%s): %w", resp.Status, err)
	}
	if _, err := io.WriteString(w, reply.Output); err != nil {
		return err
	}
	switch {
	case reply.Error != "":
		return errors.New(reply.Error)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("the server replied %s", resp.Status)
	}
	return nil
}

// runAction carries out a through the running server if there is one, else
// over a connection of its own. Once the server has been asked, its answer is
// final.
func runAction(a action, timeout time.Duration) error {
	base, running, err := findServer()
	if err != nil {
		return err
	}
	if running {
		debugf("using the server at %s", base)
		return forward(os.Stdout, base, a)
	}
	return runDirect(a, timeout)
}
