# `serve`: keep the light connected

## Intent
Each `amaranctl` run can take 30 seconds or more. Every run scans, connects,
discovers services and sets up the mesh filter, then disconnects; `toggle` and
relative `brightness` do it twice. A long-running `amaranctl serve` keeps one
Bluetooth connection open so that commands reach the light in near real time.

It is a general server for any client. The first other client will be a Stream
Deck plugin, in its own repo.

## Goals
- `amaranctl serve` connects, stays connected and serves a local HTTP API.
- `on`, `off`, `toggle`, `status` and `brightness` use the server when it is
  running, with the same output and exit codes as today, and work as today when
  it isn't.
- With the link up and the light answering, a command finishes in under 1 second.
  This is a target, not yet measured.

## Non-goals
- Any Stream Deck code or knowledge. The plugin's changes are separate work.
- Making one-off runs (no server) faster.
- Starting the server automatically, installing a Windows service, or a tray icon.
- Access from other machines, or authentication.
- Pushing state changes to clients, fades, or colour/CCT commands.

## Anti-goals
- Reporting a state the light did not just send.
- Stepping or toggling twice for one request.
- A web page open in a browser being able to control the lights.

## Constraints
- One light is paired today. The speed target is for that; more lights take
  longer, and the send repeats and reply waits stay as they are.
- Windows only (WinRT), as today.
- One sender at a time: the mesh sequence number only moves forward.
- amaran Desktop may not be able to reach the light while the server holds it.

## Approaches
1. **Local HTTP server (chosen).** Easy to test with `curl`, usable by any
   client, and the CLI can go through it. Costs a port and browser protection.
2. **Child process over stdin/stdout.** No port, but only its parent can use it,
   so the CLI would compete for the light.
3. **WebSocket.** Can push state to clients. More code on both sides, and it is
   unknown whether fixtures report changes unasked.

Wolfy picked 1, and asked that the server be independent of the Stream Deck.

## Design
Everything below beyond the choice of approach is a proposal of mine.

### Running it
- `amaranctl serve [--port N]`, in the foreground, default port 7420, bound to
  `127.0.0.1` only. `-v` logs as today, and `-timeout` sets the scan time.
- It takes the port before touching Bluetooth, so a second server fails at once.
- It starts even if no light can be found, and keeps trying.
- Ctrl+C disconnects cleanly and exits.
- It writes its port to `server.json` next to `config.json`, so the CLI finds a
  server on a non-default port. A stale file is harmless.

### API
| Request | Body or query | Does |
|---|---|---|
| `GET /v1/health` | | says whether the Bluetooth link is up |
| `GET /v1/status` | `?target=` | asks the lights for their state |
| `POST /v1/on`, `/v1/off` | `{"target": ""}` | switches |
| `POST /v1/toggle` | `{"target": ""}` | reads, then sends explicit on or off |
| `POST /v1/brightness` | `{"value": "+10", "target": ""}` | sets or steps |

`target` and `value` mean what they mean on the command line, and `target` may be
omitted. Replies are JSON with one entry per light (key, name and what is known
of its state: on/off, brightness, colour) and an error message when any part
failed. For `on`, `off` and absolute `brightness`, nothing is read back, so the
reply says what was sent, as the CLI does now. HTTP status tells apart success,
a bad request, lights that didn't answer, and no Bluetooth link.

### Connection
- The server connects at start and reconnects with backoff after a drop.
- A request that arrives while the link is down waits for it, then fails saying
  the server is still connecting. The 10 seconds counts from arrival, including
  time queued. It is never held and applied later, even when a direct run would
  have kept trying.
- If the link drops during a request, it reconnects and retries once within those
  10 seconds. Retried sends carry the same absolute values, so nothing steps twice.
- Requests run one at a time, in arrival order.
- A status reply that arrived before the current request is never used.
- There is no idle disconnect. Stopping the server releases the light.

### CLI
- A command tries the server first. Only if nothing is listening does it run
  directly. Once a request has been sent, a failure is reported and the command
  is not also run directly.
- `-v` and `-timeout` on a client command don't change the running server.
- `setup` refuses to run while the server is up, so the two don't overwrite each
  other's `config.json`. `lights` and `scan` run as today.

### Browser protection
The server rejects requests that carry an `Origin` header, requests whose `Host`
is not `127.0.0.1` or `localhost`, and `POST`s that are not
`application/json`. Other programs on this PC can use it freely.

## Testing
The API, request queue, reconnect behaviour and CLI forwarding are testable on
Linux against a fake mesh link, like the existing protocol tests. Timing and
reconnect need a check on real hardware.

## Unverified
- Whether Windows and the fixture keep an idle link open for hours. If they
  don't, reconnect covers it, but a press during a slow reconnect fails.
- Where one-off runs spend their 30 seconds. A `-v status` run on 2026-12-25
  connected and was answered on the first try, with no retries, so the time is in
  scanning, connecting and fixed waits, which the server pays once. The log had
  no timestamps.
- `brightness` (`0x8F`) has not been confirmed on hardware.

## Confirmed
`status` and `toggle` work on the real light (an LS C300d II).

## Left to the builder
Code layout, the exact JSON field names and status codes, backoff timings, and
how the server learns that the link dropped while idle.
