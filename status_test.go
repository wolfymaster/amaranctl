package main

import (
	"reflect"
	"strings"
	"testing"
)

var testLights = []light{
	{Key: "c300d", Name: "LS C300d II", Address: 2},
	{Key: "key-60x", Name: "amaran 60x", Address: 3},
}

func TestTargetLights(t *testing.T) {
	c := &config{Lights: testLights, GroupAll: 0xC000}
	for target, want := range map[string]int{"": 2, "all": 2, "C300D": 1} {
		got, err := c.targetLights(target)
		if err != nil || len(got) != want {
			t.Errorf("%q: %v %v", target, got, err)
		}
	}
	if _, err := c.targetLights("nope"); err == nil {
		t.Error("no match should error")
	}
	if _, err := (&config{}).targetLights(""); err == nil {
		t.Error("no configured lights should error")
	}
}

func TestToggleTargets(t *testing.T) {
	on, off := lightState{On: true}, lightState{}
	for name, tc := range map[string]struct {
		states          map[uint16]lightState
		turnOn          bool
		replied, silent int
	}{
		"all off":  {map[uint16]lightState{2: off, 3: off}, true, 2, 0},
		"mixed":    {map[uint16]lightState{2: on, 3: off}, false, 2, 0},
		"all on":   {map[uint16]lightState{2: on, 3: on}, false, 2, 0},
		"one mute": {map[uint16]lightState{3: off}, true, 1, 1},
		"none":     {nil, true, 0, 2},
	} {
		turnOn, replied, silent := toggleTargets(testLights, tc.states)
		if turnOn != tc.turnOn || len(replied) != tc.replied || len(silent) != tc.silent {
			t.Errorf("%s: on=%v replied=%v silent=%v", name, turnOn, replied, silent)
		}
	}
}

func TestToggle(t *testing.T) {
	for name, tc := range map[string]struct {
		states map[uint16]lightState
		sent   []uint16 // nil means nothing was switched
		out    string
		err    string
	}{
		"both": {map[uint16]lightState{2: {}, 3: {}}, []uint16{2, 3}, "c300d: on\nkey-60x: on\n", ""},
		"one mute": {map[uint16]lightState{3: {On: true}}, []uint16{3},
			"c300d: no reply\nkey-60x: off\n", "no reply from c300d"},
		"none": {nil, nil, "c300d: no reply\nkey-60x: no reply\n", "no reply from c300d, key-60x"},
	} {
		var sent []uint16
		queries := 0
		var out strings.Builder
		err := toggle(&out, testLights,
			func([]uint16) (map[uint16]lightState, error) { queries++; return tc.states, nil },
			func(dsts []uint16, on bool) error { sent = dsts; return nil })
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if queries != 1 || !reflect.DeepEqual(sent, tc.sent) || out.String() != tc.out || msg != tc.err {
			t.Errorf("%s: queries=%d sent=%v out=%q err=%q", name, queries, sent, out.String(), msg)
		}
	}
}

func TestStatus(t *testing.T) {
	var out strings.Builder
	err := status(&out, testLights, func(addrs []uint16) (map[uint16]lightState, error) {
		return map[uint16]lightState{2: {On: true, Intensity: 400, Kelvin: 5600}}, nil
	})
	if out.String() != "c300d: on, 40%, 5600K\nkey-60x: no reply\n" {
		t.Errorf("out %q", out.String())
	}
	if err == nil || err.Error() != "no reply from key-60x" {
		t.Errorf("err %v", err)
	}
}

func TestRecordReply(t *testing.T) {
	states := map[uint16]lightState{}
	other := statusPayload(1<<8, 0, 0x0A)
	good := statusPayload(1<<8|uint64(560)<<52|uint64(10)<<45, 100, 0x82)

	bad := append([]byte{}, good...)
	bad[0]++
	recordReply(states, 2, bad)
	if len(states) != 0 {
		t.Fatalf("corrupt reply recorded: %v", states)
	}
	recordReply(states, 2, other)
	if got := states[2].String(); got != "unrecognised reply (type 0x0a)" || answered(states) != 0 {
		t.Errorf("unrecognised: %q answered=%d", got, answered(states))
	}
	recordReply(states, 2, good)
	recordReply(states, 2, other)
	if got := states[2].String(); got != "on, 40%, 5600K" || answered(states) != 1 {
		t.Errorf("good state: %q answered=%d", got, answered(states))
	}
}

func TestUnrecognisedReplyIsLeftAlone(t *testing.T) {
	states := map[uint16]lightState{2: {Unknown: true, Type: 0x0A}}
	query := func([]uint16) (map[uint16]lightState, error) { return states, nil }
	const wantOut = "c300d: unrecognised reply (type 0x0a)\nkey-60x: no reply\n"
	const wantErr = "no reply from key-60x; unrecognised reply from c300d"

	var sent []uint16
	var toggled, shown strings.Builder
	toggleErr := toggle(&toggled, testLights, query, func(d []uint16, _ bool) error { sent = d; return nil })
	statusErr := status(&shown, testLights, query)
	if sent != nil {
		t.Errorf("switched %v", sent)
	}
	for name, got := range map[string]string{"toggle": toggled.String(), "status": shown.String()} {
		if got != wantOut {
			t.Errorf("%s out %q", name, got)
		}
	}
	for _, err := range []error{toggleErr, statusErr} {
		if err == nil || err.Error() != wantErr {
			t.Errorf("err %v", err)
		}
	}
}
