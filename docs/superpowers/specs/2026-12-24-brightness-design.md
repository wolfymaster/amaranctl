# `brightness`

## Intent
Set how bright a light is from the command line, not just its power state.

## Goals
- `amaranctl brightness 40 [TARGET]`: set brightness to 40%.
- `amaranctl brightness +10 [TARGET]` / `-10`: step up or down, in percentage
  points, from each light's current level.
- TARGET works as it does for `on`/`off`, default all lights.

## Non-goals
Setting CCT or colour. A brightness option on `on`.

## Anti-goals
Changing a light's colour or power as a side effect.

## Approaches
1. **Separate `brightness` command (chosen).** Changes brightness only and fits
   the existing command pattern. On-at-40% takes two commands.
2. `on --brightness 40`. One step, but can't adjust without sending "on".
3. Resend colour and brightness together (CCT/HSI command). Needs a reply first
   and risks disturbing colour. Fallback if `0x8F` doesn't work.

## Decisions
- Opcode `0x26`, `cmd_type 0x8F`, intensity 0..1000 (percent x 10).
- Values are 0-100 with at most one decimal. A leading `+` or `-` means relative.
  An absolute value outside the range is an error.
- A step is clamped to 0-100.
- Relative: read status, then send each light its own absolute value, so lights
  at different levels each move by the step and a repeated send can't step twice.
- Relative: a light with no readable reply is reported and left alone. The others
  still change, and the exit code is non-zero (as `toggle` does).
- Absolute: no status read; sent like `on`/`off`.
- No power command is sent. Lights that are off are treated like any other.
- Output is one line with the new level, per light for relative steps.

## Unverified
- Neither reference project records testing `0x8F` on a given model. Check with
  `status` on real hardware after setting.
- Whether `0x8F` wakes a light that is off, and whether an off light reports its
  stored level, is unknown. Check both on hardware.
