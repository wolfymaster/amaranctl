package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	ossignal "os/signal" // proxy.go has its own signal
	"strconv"
	"time"
)

// seqBlock is how many sequence numbers the server reserves at a time.
const seqBlock = 256

// shutdownWait bounds each half of stopping: finishing HTTP requests, then
// closing the link. A scan or connect in progress can't be interrupted.
var shutdownWait = 3 * time.Second

// cmdServe serves the HTTP API until Ctrl+C.
func cmdServe(args []string, scanTimeout time.Duration) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	port := fs.Int("port", defaultPort, "port to listen on, on 127.0.0.1")
	_ = fs.Parse(args)
	if fs.NArg() > 0 {
		return errors.New("usage: amaranctl serve [--port N]")
	}

	// Take the port before anything else, so a second server fails at once.
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		return err
	}
	defer l.Close()
	if err := refuseSecondServer(l.Addr().(*net.TCPAddr).Port); err != nil {
		return err
	}

	c, path, err := loadConfig()
	if err != nil {
		return err
	}
	save := func(seq uint32) error { c.Seq = seq; return saveConfig(c, path) }
	dial, err := newDialer(c, save, scanTimeout)
	if err != nil {
		return err
	}

	ctx, stop := ossignal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	context.AfterFunc(ctx, stop) // a second Ctrl+C kills the process
	return serveOn(ctx, l, c, dial, os.Stdout, os.Stderr)
}

// refuseSecondServer fails if a server is running on another port: two would
// reserve sequence numbers from the same config. port is the one just bound,
// which is not probed as nothing answers on it yet.
func refuseSecondServer(port int) error {
	other, err := serverPort()
	if err != nil || other == port {
		return err
	}
	_, running, err := findServer()
	if err != nil {
		return err
	}
	if running {
		return fmt.Errorf("a server is already running on port %d", other)
	}
	return nil
}

// serveOn serves the API on l over a link kept up with dial, until ctx ends or
// serving fails. The link is closed before it returns, unless a dial or a
// request in progress outlasts both waits.
func serveOn(ctx context.Context, l net.Listener, c *config, dial dialFunc, out, errOut io.Writer) error {
	port := l.Addr().(*net.TCPAddr).Port
	if err := writeServerFile(port); err != nil {
		return err
	}
	fmt.Fprintf(out, "listening on http://127.0.0.1:%d\n", port)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m := newLinkManager(announce(dial, out, errOut))
	closed := make(chan struct{})
	go func() { m.run(ctx); close(closed) }()

	srv := &http.Server{Handler: newHandler(c, m), ReadHeaderTimeout: 5 * time.Second}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()

	var err error
	select {
	case <-ctx.Done():
	case err = <-served:
		err = fmt.Errorf("serve: %w", err)
	}
	cancel() // turns away requests still waiting for a link

	wait, done := context.WithTimeout(context.Background(), shutdownWait)
	defer done()
	if srv.Shutdown(wait) != nil {
		_ = srv.Close()
	}
	select {
	case <-closed:
	case <-time.After(shutdownWait):
		debugf("gave up waiting for the Bluetooth link")
	}
	return err
}

// announcedLink reports when the manager drops it.
type announcedLink struct {
	link
	out io.Writer
}

func (l announcedLink) close() {
	l.link.close()
	fmt.Fprintln(l.out, "disconnected from the lights")
}

// announce wraps dial so that each link coming up or dropping is reported, as
// is the first failure to connect at the start and after each drop.
func announce(dial dialFunc, out, errOut io.Writer) dialFunc {
	reported := false
	return func() (link, error) {
		l, err := noPanic(dial)
		if err != nil {
			if !reported {
				reported = true
				fmt.Fprintf(errOut, "amaranctl: can't connect to the lights, will keep trying: %v\n"+
					"amaranctl: if amaran Desktop is running, quit it, as it may be holding the light\n", err)
			}
			return nil, err
		}
		reported = false
		fmt.Fprintln(out, "connected to the lights")
		return announcedLink{l, out}, nil
	}
}
