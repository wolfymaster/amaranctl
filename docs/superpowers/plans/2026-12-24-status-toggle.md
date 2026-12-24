# status and toggle Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add `amaranctl status [TARGET]` and `amaranctl toggle [TARGET]`.

**Architecture:** Protocol parsing (platform independent, tested) goes in `mesh.go`. `ble_windows.go` shares one connect/retry path between switching and querying. Command logic stays in `main.go` and a new `status.go`.

**Tech Stack:** Go 1.24, tinygo.org/x/bluetooth. No new dependencies.

**Spec:** `docs/superpowers/specs/2026-12-24-status-toggle-design.md`

## Global Constraints
- Go is at `/usr/local/go/bin/go`. Tests run on Linux. BLE code must also pass `GOOS=windows go vet ./...`.
- Source stays `0x7F01` (or configured). Replies are addressed to `0x0001`.
- TARGET behaves as for `on`/`off`, default all.

## Review Focus
- A retry after a dropped link must not flip a light twice: toggle reads once, then only sends explicit on/off (Task 3).
- Some lights silent: the others are still handled, exit code non-zero (Task 3).
- No light replies: nothing is switched (Task 3).
- Corrupt, foreign or non-state replies are ignored, not reported as "off" (Task 1).
- A reply split across notifications still decodes: feed it through the existing `sarReassembler` (Task 1).

---

### Task 1: Status protocol

**Files:** Modify `mesh.go`; test `mesh_test.go`

**Produces:**
- `telinkStatusRequest() []byte`: 10 bytes, `cmd_type 0x0E`, `p[0]` = sum of `p[1..9]`
- `type lightState struct { On, HSI bool; Intensity, Kelvin, GM, Hue, Sat int }` (Intensity 0..1000)
- `decodeTelinkStatus(p []byte) (lightState, bool)`
- `ccmDecrypt(key, nonce, data []byte, micLen int) ([]byte, bool)`
- `(k *meshKeys) parseAccessPDU(pdu []byte, iv uint32) (src, dst uint16, access []byte, ok bool)`: accepts only unsegmented app-key network PDUs of our NID and AID
- `(s lightState) String() string`

Port the bit layout from `decode_status` in R44VC0RP/amcli `src/amaran_cli/telink.py`: `cmd = p[9]&0x7F`, `0x02` is CCT, `0x01` is HSI, anything else is not a state.

- [ ] **Step 1: Write failing tests**
  - `TestTelinkStatusRequest`: hex is `0e00000000000000000e`
  - `TestDecodeStatus`: build payloads with that layout. CCT at 40% and 5600K gives `String()` = `on, 40%, 5600K`. HSI gives `on, 50%, hue 120, sat 80`. Bit 8 clear gives `off`. Bad checksum, short input and `cmd 0x0A` give `ok == false`.
  - `TestParseAccessPDU`: round-trip `accessPDU(seq, 10, 0x0001, iv, 0x26, payload)`, also after `segmentProxyPDU(pdu, 12)` and `sarReassembler`. A flipped byte or another NetKey gives `ok == false`.
- [ ] **Step 2:** `go test ./...` fails on undefined names.
- [ ] **Step 3:** Implement the signatures above.
- [ ] **Step 4:** `go test ./...` passes.
- [ ] **Step 5:** Commit `Add Telink status decoding`.

### Task 2: Query over Bluetooth

**Files:** Modify `ble_windows.go`, `ble_other.go`

**Consumes:** Task 1.

**Produces:** `queryStatus(c *config, saveSeq func(uint32) error, addrs []uint16, timeout time.Duration) (map[uint16]lightState, error)`. A missing key means no reply.

- [ ] **Step 1:** Extract the sequence reservation, scan and connect retry loop from `sendOnOff` into `withProxy(c, saveSeq, block uint32, timeout, fn func(p *proxyLink, k *meshKeys, seq func() uint32) error) error`.
- [ ] **Step 2:** `handshake` takes extra filter addresses; querying adds `0x0001`. `onNotify` collects type-network PDUs whose access opcode is `0x26` and whose `src` is a queried address.
- [ ] **Step 3:** Request each light's unicast address, up to 3 rounds for those still silent, waiting up to 1.5s per round.
- [ ] **Step 4:** `go test ./... && GOOS=windows go vet ./...` passes.
- [ ] **Step 5:** Commit `Query light status over the mesh proxy`.

### Task 3: Commands

**Files:** Create `status.go`, `status_test.go`; modify `main.go`, `config.go`, `README.md`

**Produces:**
- `(c *config) targetLights(target string) ([]light, error)`: same matching as `resolveTargets`, but lists each light
- `toggleTargets(lights []light, states map[uint16]lightState) (on bool, replied, silent []light)`: `on` is true only if no replying light is on

- [ ] **Step 1: Write failing tests**
  - `TestToggleTargets`: all off gives `on == true`; mixed and all on give `on == false`; a light without a state is in `silent`, not `replied`; an empty map gives empty `replied`.
  - `TestTargetLights`: `""` and `all` list every light; `c300d` filters; no match errors.
- [ ] **Step 2:** `go test ./...` fails.
- [ ] **Step 3:** Implement. `status` prints `key: state` or `key: no reply`. `toggle` calls `queryStatus` once, then `sendOnOff` to the replying lights' unicast addresses, skipping it when none replied. Either command returns an error if any light was silent. Update usage text and README, noting replies go to `0x0001`.
- [ ] **Step 4:** `go test ./... && GOOS=windows go vet ./... && GOOS=windows go build -o /dev/null .` passes.
- [ ] **Step 5:** Commit `Add status and toggle commands`.

### Manual check (needs the light, on Windows)
Run `amaranctl -v status`, change the light with its own buttons, run it again, then `amaranctl toggle`. If there are no replies, try `amaranctl setup --src 0x0001`.
