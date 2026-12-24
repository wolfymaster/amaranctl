# `status` and `toggle`

## Intent
Read what each light is doing now, and flip it without knowing its state first.

## Goals
- `amaranctl status [TARGET]`: one line per light, e.g. `c300d: on, 40%, 5600K`,
  hue/saturation in colour mode, `off`, or `no reply`.
- `amaranctl toggle [TARGET]`: read the state, send the opposite.
- TARGET works as it does for `on`/`off`, default all lights.

## Non-goals
Setting brightness, CCT or colour. A background daemon.

## Approaches
1. **Ask the light (chosen).** Correct after changes made on the light or in
   amaran Desktop. Needs receiving and decoding replies.
2. Remember the last command. Simpler, but wrong after any outside change.

## Decisions
- Status request: opcode `0x26`, `cmd_type 0x0E`, sent to each light's unicast
  address (not the All group).
- Fixtures address replies to `0x0001`, whoever asked. Add `0x0001` to the proxy
  filter and keep sending from `0x7F01`.
- Toggle with mixed states turns every targeted light off.
- A light that does not reply is reported and left alone by `toggle`. The others
  are still toggled, and the exit code is non-zero.

## Risk
Receiving replies this way is untested on hardware. Neither reference project
does exactly this. Fallback to try: `setup --src 0x0001`.
