package main

import (
	"encoding/hex"
	"reflect"
	"strings"
	"testing"
)

func TestTelinkBrightness(t *testing.T) {
	for level, want := range map[int]string{
		0: "8f00000000000000008f", 10: "1100000000000080028f", 500: "0c000000000000007d8f",
		750: "ca00000000000080bb8f", 1000: "8900000000000000fa8f",
	} {
		if got := hex.EncodeToString(telinkBrightness(level)); got != want {
			t.Errorf("%d: %s, want %s", level, got, want)
		}
	}
}

func TestParseBrightness(t *testing.T) {
	for in, want := range map[string]struct {
		level    int
		relative bool
	}{
		"40": {400, false}, "40%": {400, false}, "0": {0, false}, "100": {1000, false},
		"12.5": {125, false}, "+10": {100, true}, "-10": {-100, true},
		"+0.1": {1, true}, "+250": {1000, true}, "-250": {-1000, true},
	} {
		level, relative, err := parseBrightness(in)
		if err != nil || level != want.level || relative != want.relative {
			t.Errorf("%q: %d %v %v", in, level, relative, err)
		}
	}
	for _, in := range []string{"", "c300d", "101", "100.1", "12.55", "1e2", "NaN", "+", "++5", ".5", "%"} {
		if _, _, err := parseBrightness(in); err == nil {
			t.Errorf("%q: want error", in)
		}
	}
}

func TestStepBrightness(t *testing.T) {
	at := func(n int) lightState { return lightState{On: true, Intensity: n} }
	cmd := func(dst uint16, level int) command { return command{dst, telinkBrightness(level)} }
	for name, tc := range map[string]struct {
		states map[uint16]lightState
		delta  int
		sent   []command // nil means nothing was sent
		out    string
		err    string
	}{
		"own levels": {map[uint16]lightState{2: at(200), 3: at(600)}, 100,
			[]command{cmd(2, 300), cmd(3, 700)}, "c300d: 30%\nkey-60x: 70%\n", ""},
		"clamped": {map[uint16]lightState{2: at(1000), 3: at(950)}, 100,
			[]command{cmd(2, 1000), cmd(3, 1000)}, "c300d: 100%\nkey-60x: 100%\n", ""},
		"floor, one off": {map[uint16]lightState{2: {Intensity: 400}, 3: at(50)}, -100,
			[]command{cmd(2, 300), cmd(3, 0)}, "c300d: 30%\nkey-60x: 0%\n", ""},
		"one mute": {map[uint16]lightState{3: at(400)}, 125,
			[]command{cmd(3, 525)}, "c300d: no reply\nkey-60x: 52.5%\n", "no reply from c300d"},
		"unreadable": {map[uint16]lightState{2: {Unknown: true, Type: 0x0A}}, 100, nil,
			"c300d: unrecognised reply (type 0x0a)\nkey-60x: no reply\n",
			"no reply from key-60x; unrecognised reply from c300d"},
	} {
		var sent []command
		var out strings.Builder
		err := stepBrightness(&out, testLights, tc.delta,
			func([]uint16) (map[uint16]lightState, error) { return tc.states, nil },
			func(c []command) error { sent = c; return nil })
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if !reflect.DeepEqual(sent, tc.sent) || out.String() != tc.out || msg != tc.err {
			t.Errorf("%s: sent=%v out=%q err=%q", name, sent, out.String(), msg)
		}
	}
}
