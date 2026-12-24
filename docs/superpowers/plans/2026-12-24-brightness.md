# `brightness` Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add `amaranctl brightness <percent|+step|-step> [TARGET]`.

**Architecture:** A new `0x8F` payload builder, plus `brightness.go` for parsing and the relative read-then-write logic, shaped like `toggle` with injected query and send functions. The BLE send is generalised so each destination can get its own payload over one connection.

**Tech Stack:** Go 1.24, tinygo.org/x/bluetooth. No new dependencies.

**Spec:** `docs/superpowers/specs/2026-12-24-brightness-design.md`

## Global Constraints

- Go is at `/usr/local/go/bin/go`. Tests run on Linux. BLE code must also pass `GOOS=windows go vet ./...`.
- Opcode `0x26`, `cmd_type 0x8F`, intensity 0..1000 (percent x 10).
- Values are 0-100 with at most one decimal. A leading `+` or `-` means relative.
- No power command is sent.

## Review Focus

- `40%` typed with a percent sign: accepted as 40.
- Arguments swapped (`brightness c300d 40`) or no value: clear error, nothing sent.
- `+10` on a light already at 100%: stays at 100%, not an error.
- A light that is off: output reports the level only and does not claim it is on.
- A light that answers with an unreadable reply during a relative step: left alone and named in the error.

---

### Task 1: Payload and value parsing

**Files:**
- Modify: `mesh.go` (beside `telinkOnOff`)
- Create: `brightness.go`, `brightness_test.go`

**Interfaces:**
- Produces: `telinkBrightness(level int) []byte` (level 0..1000).
- Produces: `parseBrightness(s string) (level int, relative bool, err error)`. `level` is in tenths of a percent, and negative only for a relative step down.

- [ ] **Step 1: Write the failing tests** in `brightness_test.go`

```go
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
```

- [ ] **Step 2:** Run `/usr/local/go/bin/go test ./...`. Expected: FAIL, undefined `telinkBrightness` and `parseBrightness`.
- [ ] **Step 3:** Implement `telinkBrightness` in `mesh.go`: `p[7] = byte(level&3) << 6`, `p[8] = byte(level >> 2)`, `p[9] = 0x8F`, checksum in `p[0]` as `telinkOnOff` does. Implement `parseBrightness` in `brightness.go`: match `^[+-]?\d+(\.\d)?%?$`, convert to tenths, reject absolute values over 1000, clamp relative steps to ±1000.
- [ ] **Step 4:** Run `/usr/local/go/bin/go test ./...`. Expected: PASS.
- [ ] **Step 5:** Commit: `git add mesh.go brightness.go brightness_test.go && git commit -m "Add Telink brightness payload and value parsing"`

### Task 2: The `brightness` command

**Files:**
- Modify: `brightness.go`, `brightness_test.go`, `ble_windows.go` (`sendOnOff`), `ble_other.go`, `main.go` (usage, `run`), `README.md`

**Interfaces:**
- Consumes: Task 1; existing `queryFunc`, `unreadError`, `addresses`, `targetLights`, `resolveTargets`.
- Produces: `type command struct { dst uint16; params []byte }`
- Produces: `sendCommands(c *config, saveSeq func(uint32) error, cmds []command, scanTimeout time.Duration) error` in both BLE files. `sendOnOff` stays, with its current signature; on Windows it builds commands and calls `sendCommands`.
- Produces: `stepBrightness(w io.Writer, lights []light, delta int, query queryFunc, send func([]command) error) error`
- Produces: `cmdBrightness(args []string, timeout time.Duration) error`

- [ ] **Step 1: Write the failing test** in `brightness_test.go`

```go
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
```

- [ ] **Step 2:** Run `/usr/local/go/bin/go test ./...`. Expected: FAIL, undefined `command` and `stepBrightness`.
- [ ] **Step 3:** Implement.
  - `command` goes in `brightness.go`. `stepBrightness` follows `toggle` in `status.go`: query once, clamp each new level to 0..1000, send only if there is something to send, print after sending, return `unreadError`.
  - `sendCommands` is today's `sendOnOff` body over `cmds` (3 sends each, block `2 + 3*len(cmds)`). The `ble_other.go` stub returns `errWindowsOnly`.
  - `cmdBrightness`: `args[0]` is the value and the rest, joined by spaces, is TARGET. With no args, return `usage: amaranctl brightness <0-100|+N|-N> [TARGET]`. Parse before loading config. Absolute uses `resolveTargets` and prints `<names>: N%`, like `cmdOnOff`. Relative uses `targetLights`, `queryStatus` and `sendCommands`.
  - `main.go`: add `case "brightness"`, and the usage line `amaranctl brightness N|+N|-N [TARGET]      set or step brightness, 0-100%`.
  - `README.md`: add `brightness 40` and `brightness -10 c300d` to Usage, and a short "Brightness" section noting that no power command is sent, relative steps need status replies, and `0x8F` is not yet verified on hardware.
- [ ] **Step 4:** Run `/usr/local/go/bin/go test ./... && GOOS=windows /usr/local/go/bin/go vet ./... && GOOS=windows /usr/local/go/bin/go build -o /dev/null .`. Expected: PASS.
- [ ] **Step 5:** Commit: `git add brightness.go brightness_test.go ble_windows.go ble_other.go main.go README.md && git commit -m "Add brightness command"`

## After implementation: check on the light (needs the user)

1. `brightness 40`, then `status`: reports 40%.
2. `brightness +10`, then `status`: reports 50%.
3. `off`, then `brightness 20`: note whether the light wakes, and what `status` shows.
