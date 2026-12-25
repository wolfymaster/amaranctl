package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestExecute(t *testing.T) {
	c := &config{Lights: testLights, GroupAll: 0xC000}
	for name, tc := range map[string]struct {
		a    action
		sent []command
		out  string
	}{
		"on all":   {action{Name: "on"}, []command{{0xC000, telinkOnOff(true)}}, "all: on\n"},
		"off one":  {action{Name: "off", Target: "c300d"}, []command{{2, telinkOnOff(false)}}, "LS C300d II: off\n"},
		"absolute": {action{Name: "brightness", Value: "40"}, []command{{0xC000, telinkBrightness(400)}}, "all: 40%\n"},
	} {
		var sent []command
		var out strings.Builder
		err := c.execute(&out, tc.a, nil, func(cmds []command) error { sent = cmds; return nil })
		if err != nil || out.String() != tc.out || !reflect.DeepEqual(sent, tc.sent) {
			t.Errorf("%s: %v %q %v", name, err, out.String(), sent)
		}
	}
}

func TestExecuteReadsFirst(t *testing.T) {
	c := &config{Lights: testLights, GroupAll: 0xC000}
	states := map[uint16]lightState{2: {On: true, Intensity: 400, Kelvin: 5600}, 3: {Intensity: 200, Kelvin: 3200}}
	for name, tc := range map[string]struct {
		a    action
		sent []command // nil means nothing was sent
		out  string
	}{
		"status": {action{Name: "status"}, nil, "c300d: on, 40%, 5600K\nkey-60x: off\n"},
		"toggle": {action{Name: "toggle"}, []command{{2, telinkOnOff(false)}, {3, telinkOnOff(false)}},
			"c300d: off\nkey-60x: off\n"},
		"step": {action{Name: "brightness", Value: "+10", Target: "c300d"},
			[]command{{2, telinkBrightness(500)}}, "c300d: 50%\n"},
	} {
		var sent []command
		var out strings.Builder
		err := c.execute(&out, tc.a,
			func([]uint16) (map[uint16]lightState, error) { return states, nil },
			func(cmds []command) error { sent = cmds; return nil })
		if err != nil || out.String() != tc.out || !reflect.DeepEqual(sent, tc.sent) {
			t.Errorf("%s: %v %q %v", name, err, out.String(), sent)
		}
	}
}

func TestExecuteSendFails(t *testing.T) {
	c := &config{Lights: testLights, GroupAll: 0xC000}
	var out strings.Builder
	err := c.execute(&out, action{Name: "on"}, nil, func([]command) error { return errLinkDropped })
	if err != errLinkDropped || out.String() != "" {
		t.Errorf("%v %q", err, out.String())
	}
}

func TestValidate(t *testing.T) {
	c := &config{Lights: testLights, GroupAll: 0xC000}
	for _, a := range []action{
		{Name: "on", Target: "nope"},
		{Name: "brightness"},
		{Name: "brightness", Value: "101"},
		{Name: "dance"},
	} {
		if c.validate(a) == nil {
			t.Errorf("%+v should be rejected", a)
		}
	}
	if err := c.validate(action{Name: "brightness", Value: "-10"}); err != nil {
		t.Error(err)
	}
}

// Only commands that work per light need lights in the config.
func TestValidateNoLights(t *testing.T) {
	c := &config{GroupAll: 0xC000}
	for _, a := range []action{{Name: "on"}, {Name: "off"}, {Name: "brightness", Value: "40"}} {
		if err := c.validate(a); err != nil {
			t.Errorf("%+v: %v", a, err)
		}
	}
	for _, a := range []action{{Name: "status"}, {Name: "toggle"}, {Name: "brightness", Value: "+10"}} {
		err := c.validate(a)
		if err == nil || err.Error() != "no lights in config, run `amaranctl setup`" {
			t.Errorf("%+v: %v", a, err)
		}
	}
}
