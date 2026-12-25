package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// action is one light command, as asked for on the command line or by a client.
type action struct {
	Name   string // on, off, toggle, status or brightness
	Target string
	Value  string // brightness only
}

type sendCommandsFunc func([]command) error

var errBrightnessUsage = errors.New("usage: amaranctl brightness <0-100|+N|-N> [TARGET]")

// resolved is an action checked against the config.
type resolved struct {
	lights   []light  // status, toggle and relative brightness work per light
	dsts     []uint16 // on, off and absolute brightness can use the group
	names    []string
	level    int
	relative bool
}

func (c *config) resolve(a action) (r resolved, err error) {
	switch a.Name {
	case "on", "off":
	case "status", "toggle":
		r.lights, err = c.targetLights(a.Target)
		return r, err
	case "brightness":
		if a.Value == "" {
			return r, errBrightnessUsage
		}
		if r.level, r.relative, err = parseBrightness(a.Value); err != nil {
			return r, err
		}
		if r.relative {
			r.lights, err = c.targetLights(a.Target)
			return r, err
		}
	default:
		return r, fmt.Errorf("unknown command %q", a.Name)
	}
	r.dsts, r.names, err = c.resolveTargets(a.Target)
	return r, err
}

// validate reports what is wrong with an action, without touching Bluetooth.
func (c *config) validate(a action) error {
	_, err := c.resolve(a)
	return err
}

// execute carries out an action, writing what the user should see to w.
func (c *config) execute(w io.Writer, a action, query queryFunc, send sendCommandsFunc) error {
	r, err := c.resolve(a)
	if err != nil {
		return err
	}
	switch {
	case a.Name == "status":
		return status(w, r.lights, query)
	case a.Name == "toggle":
		return toggle(w, r.lights, query, func(dsts []uint16, on bool) error {
			return send(commandsFor(dsts, telinkOnOff(on)))
		})
	case r.relative:
		return stepBrightness(w, r.lights, r.level, query, send)
	}

	var params []byte
	var state string
	if a.Name == "brightness" {
		params, state = telinkBrightness(r.level), percent(r.level)
	} else {
		params, state = telinkOnOff(a.Name == "on"), a.Name
	}
	if err := send(commandsFor(r.dsts, params)); err != nil {
		return err
	}
	fmt.Fprintf(w, "%s: %s\n", strings.Join(r.names, ", "), state)
	return nil
}

// commandsFor addresses the same payload to each destination.
func commandsFor(dsts []uint16, params []byte) []command {
	var cmds []command
	for _, d := range dsts {
		cmds = append(cmds, command{d, params})
	}
	return cmds
}

// runDirect carries out an action over a Bluetooth connection of its own.
func runDirect(a action, timeout time.Duration) error {
	c, path, err := loadConfig()
	if err != nil {
		return err
	}
	save := func(seq uint32) error { c.Seq = seq; return saveConfig(c, path) }
	return c.execute(os.Stdout, a,
		func(addrs []uint16) (map[uint16]lightState, error) { return queryStatus(c, save, addrs, timeout) },
		func(cmds []command) error { return sendCommands(c, save, cmds, timeout) })
}
