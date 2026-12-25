package main

import (
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// command is one Telink payload for one mesh destination.
type command struct {
	dst    uint16
	params []byte
}

var brightnessRe = regexp.MustCompile(`^[+-]?\d+(\.\d)?%?$`)

// parseBrightness reads "40", "+10" or "-12.5". level is in tenths of a
// percent; a leading sign makes it a relative step, negative meaning down.
func parseBrightness(s string) (level int, relative bool, err error) {
	bad := fmt.Errorf("brightness must be 0-100, +N or -N with at most one decimal, got %q", s)
	if !brightnessRe.MatchString(s) {
		return 0, false, bad
	}
	v, err := strconv.ParseFloat(strings.TrimSuffix(s, "%"), 64)
	if err != nil {
		return 0, false, bad
	}
	relative = s[0] == '+' || s[0] == '-'
	if !relative && v > 100 {
		return 0, false, bad
	}
	return int(math.Round(max(-100, min(100, v)) * 10)), relative, nil
}

func percent(level int) string { return fmt.Sprintf("%g%%", float64(level)/10) }

// stepBrightness reads each light's level and sends it an absolute one, so a
// repeated send can never step twice. Lights it can't read are left alone.
func stepBrightness(w io.Writer, lights []light, delta int, query queryFunc, send func([]command) error) error {
	states, err := query(addresses(lights))
	if err != nil {
		return err
	}
	var cmds []command
	var unread []light
	levels := map[uint16]int{}
	for _, l := range lights {
		s, ok := states[l.Address]
		if !ok || s.Unknown {
			unread = append(unread, l)
			continue
		}
		levels[l.Address] = max(0, min(1000, s.Intensity+delta))
		cmds = append(cmds, command{l.Address, telinkBrightness(levels[l.Address])})
	}
	if len(cmds) > 0 {
		if err := send(cmds); err != nil {
			return err
		}
	}
	for _, l := range lights {
		state := "no reply"
		if level, ok := levels[l.Address]; ok {
			state = percent(level)
		} else if s, ok := states[l.Address]; ok {
			state = s.String()
		}
		fmt.Fprintf(w, "%s: %s\n", l.Key, state)
	}
	return unreadError(unread, states)
}

func cmdBrightness(args []string, timeout time.Duration) error {
	if len(args) == 0 {
		return errBrightnessUsage
	}
	// Reject a bad value before looking for the config.
	if _, _, err := parseBrightness(args[0]); err != nil {
		return err
	}
	return runAction(action{Name: "brightness", Value: args[0], Target: strings.Join(args[1:], " ")}, timeout)
}
