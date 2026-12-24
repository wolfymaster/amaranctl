package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

type (
	queryFunc func(addrs []uint16) (map[uint16]lightState, error)
	sendFunc  func(dsts []uint16, on bool) error
)

func addresses(lights []light) []uint16 {
	var out []uint16
	for _, l := range lights {
		out = append(out, l.Address)
	}
	return out
}

// unreadError reports the lights whose state we couldn't get, if any.
func unreadError(unread []light, states map[uint16]lightState) error {
	var silent, unknown []string
	for _, l := range unread {
		if _, ok := states[l.Address]; ok {
			unknown = append(unknown, l.Key)
		} else {
			silent = append(silent, l.Key)
		}
	}
	var parts []string
	if len(silent) > 0 {
		parts = append(parts, "no reply from "+strings.Join(silent, ", "))
	}
	if len(unknown) > 0 {
		parts = append(parts, "unrecognised reply from "+strings.Join(unknown, ", "))
	}
	if len(parts) == 0 {
		return nil
	}
	return errors.New(strings.Join(parts, "; "))
}

// toggleTargets decides what toggle should do: turn the lights whose state we
// read on only if none of them is on, so a mixed set ends up all off. The rest
// are returned as silent and left alone.
func toggleTargets(lights []light, states map[uint16]lightState) (on bool, replied, silent []light) {
	on = true
	for _, l := range lights {
		s, ok := states[l.Address]
		if !ok || s.Unknown {
			silent = append(silent, l)
			continue
		}
		replied = append(replied, l)
		if s.On {
			on = false
		}
	}
	return on, replied, silent
}

func status(w io.Writer, lights []light, query queryFunc) error {
	states, err := query(addresses(lights))
	if err != nil {
		return err
	}
	var silent []light
	for _, l := range lights {
		s, ok := states[l.Address]
		if !ok {
			silent = append(silent, l)
			fmt.Fprintf(w, "%s: no reply\n", l.Key)
			continue
		}
		if s.Unknown {
			silent = append(silent, l)
		}
		fmt.Fprintf(w, "%s: %s\n", l.Key, s)
	}
	return unreadError(silent, states)
}

// toggle reads the state once and then sends an explicit on or off, so that a
// retried send can never flip a light twice.
func toggle(w io.Writer, lights []light, query queryFunc, send sendFunc) error {
	states, err := query(addresses(lights))
	if err != nil {
		return err
	}
	on, replied, silent := toggleTargets(lights, states)
	if len(replied) > 0 {
		if err := send(addresses(replied), on); err != nil {
			return err
		}
	}
	for _, l := range lights {
		state := "no reply"
		if s, ok := states[l.Address]; ok {
			switch {
			case s.Unknown:
				state = s.String()
			case on:
				state = "on"
			default:
				state = "off"
			}
		}
		fmt.Fprintf(w, "%s: %s\n", l.Key, state)
	}
	return unreadError(silent, states)
}

// targetLights resolves TARGET like resolveTargets, but always to individual
// lights: status replies and toggling work per light, not per group.
func (c *config) targetLights(target string) ([]light, error) {
	dsts, _, err := c.resolveTargets(target)
	if err != nil {
		return nil, err
	}
	want := map[uint16]bool{}
	for _, d := range dsts {
		want[d] = true
	}
	var out []light
	for _, l := range c.Lights {
		if want[c.GroupAll] || want[l.Address] {
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no lights in config, run `amaranctl setup`")
	}
	return out, nil
}
