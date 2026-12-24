# amaranctl

Turn Sidus Mesh lights (Aputure / amaran, e.g. the LS C300d II) on and off
over Bluetooth from the command line, without running amaran Desktop.

Single Windows binary, no runtime. Uses WinRT Bluetooth LE.

## Install

Download `amaranctl.exe` from the latest release. It is unsigned, so Windows
SmartScreen may warn the first time you run it.

## Setup (once)

amaran Desktop has to have paired the light at least once, because its local
database holds the mesh keys.

```
amaranctl setup
```

This reads `%APPDATA%\amaran Desktop\<id>\amaran.db` (the newest one if there are
several) and writes `%APPDATA%\amaranctl\config.json` with the network/app keys,
your lights and their mesh addresses. Pass `--db PATH` to use a specific file.
Re-run it after pairing new lights in the app.

## Usage

```
amaranctl on              # all lights (mesh "All" group)
amaranctl off
amaranctl toggle          # flip; if some are on and some off, all go off
amaranctl status          # e.g. "c300d: on, 40%, 5600K"
amaranctl brightness 40   # set brightness to 40%
amaranctl brightness -10 c300d  # 10 points dimmer than it is now
amaranctl on c300d        # lights whose name/key contains "c300d"
amaranctl lights          # what setup imported
amaranctl scan            # nearby mesh proxies, yours flagged
amaranctl -v off          # verbose BLE/mesh trace on stderr
amaranctl -timeout 15s on # scan longer if the light is far away
```

If it can't connect, quit amaran Desktop first. While it holds the light's
Bluetooth link, the light may stop advertising.

### Brightness

`brightness N` sets 0-100%, with at most one decimal. `+N` and `-N` step each
light from its own current level, stopping at 0 and 100. No power command is
sent.

Steps need a status reply from the light. One that doesn't answer is left alone
and the command exits non-zero.

The brightness command (`cmd_type 0x8F`) has not been verified on hardware yet.
Check the result with `amaranctl status`.

## How it works

The fixtures run a Telink Bluetooth SIG Mesh. amaranctl:

1. scans for a fixture advertising the Mesh Proxy service (`0x1828`),
   preferring ones whose MAC is in your config;
2. connects, subscribes to Proxy Data Out (`0x2ADE`), reads the Secure Network
   Beacon for the IV index and checks its Network ID matches your mesh;
3. configures the proxy filter (Set Filter Type = whitelist, Add Addresses);
4. writes an app-key-encrypted access message with Telink vendor opcode `0x26`
   and the 10-byte on/off payload (`cmd_type 0x8C`) to Proxy Data In (`0x2ADD`),
   three times, each with a fresh sequence number.

Generic OnOff exists on the fixtures but isn't wired to the LEDs; opcode `0x26`
is what amaran's own SDK sends.

### Status

`status` and `toggle` send each light a status request (opcode `0x26`,
`cmd_type 0x0E`). Fixtures address the reply to `0x0001`, whoever asked, so
amaranctl adds that address to the proxy filter and decrypts the relayed reply.
`toggle` leaves a light alone if it doesn't reply. Both commands then exit
non-zero. If there are never any replies, run with `-v` to see the traffic, or
try `setup --src 0x0001`.

### Source address and sequence numbers

Messages are sent from unicast address `0x7F01`, not the app's provisioner
address `0x0001`, so amaranctl's sequence numbers never collide with amaran
Desktop's (fixtures drop messages whose SEQ isn't higher than the last one seen
from that source). The next SEQ is persisted in `config.json` and reserved before
each send, so it only moves forward.

If your lights ignore commands from `0x7F01`, re-run `amaranctl setup --src 0x0001`
to reuse the app's address (the configuration that the projects below verified).

## Build

```
go mod tidy
go build -trimpath -ldflags "-s -w" -o amaranctl.exe .
go test ./...
```

Needs Go 1.24+. The BLE code is Windows-only (`ble_windows.go`). Elsewhere it
builds with stubs, so the protocol tests run on any OS.

Tests cover RFC 4493 AES-CMAC vectors, the Mesh Profile §8.1 key-derivation
sample data, and byte-for-byte PDU output against an independent Python
reference (`testdata/ref.py`, built on `cryptography`). The importer test runs
if you drop a scrubbed `amaran.db` into `testdata/` (keys set to the public
test vectors in the test file).

### Releasing

Every push to `master` is built and tested. Pushing a version tag also
publishes a release with the Windows binary:

```
git tag v0.1.0
git push origin v0.1.0
```

## Credits

Protocol reverse-engineering by
[wesbos/amaran-BLE-control](https://github.com/wesbos/amaran-BLE-control) and
[R44VC0RP/amcli](https://github.com/R44VC0RP/amcli) (both macOS). amaranctl is
an independent Go implementation for Windows.
