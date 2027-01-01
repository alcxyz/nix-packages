# ADR-0021: Private screens for agents, with sway in a sandbox

**Status:** Accepted
**Date:** 2027-01-01
**Applies to:** `tools/agent-screen/`

## Context

Coding agents on a workstation sometimes need a screen: to try a desktop app,
drag something, or record a demo. Without one of their own they use the
desktop's, with its one mouse, while a person works there. Ours also lost time
by fetching a browser, writing a virtual mouse and correcting the colours of
recordings ([nix-config #1269](https://git.alc.xyz/alcxyz/nix-config/issues/1269)).

The owner's condition is that a screen disturbs neither the desktop nor game
streaming on the same computer.

## Decision

`agent-screen` starts one headless sway for each agent thread, as a systemd
user service with limits on memory and processor time.

- **Bubblewrap hides what leads to the desktop:** graphics cards, sound, input
  devices, the user's runtime directory with all its sockets, and browser
  profiles. Environment variables alone were not enough: in a test with only
  those, Chromium opened the desktop's graphics card.
- **One process holds a virtual mouse and keyboard** through the compositor's
  own protocols. On a screen without a mouse, apps see none, and a button is
  released when the program that pressed it ends. `uinput` is not an option,
  since its devices appear on the desktop too. Nor is `wtype`: it brings a
  keyboard of its own and takes it away again, and windows that open later get
  no keymap, which crashed one in a test.
- **Recordings are lossless first** and converted at the end, within the limits
  of the screen. wf-recorder's own H.264 shows white as grey.
- **It is a command and not an MCP server,** so every agent that has a shell
  can use it, and its description costs context only when asked for.

## Alternatives Considered

- **A virtual output on the desktop's own compositor:** the mouse, the
  keyboard focus and the clipboard stay shared.
- **Xvfb with xdotool, as [t3os](https://github.com/pingdotgg/t3os) does:**
  works, but shows apps in X11, while the desktops here use Wayland.
- **A virtual machine or container per agent:** more memory and a slower
  start, and the project's tools would have to be there again.

## Consequences

- Apps draw without a graphics card, so 3D is slow.
- Audio cannot be tested or recorded.
- A program sees the user's files, so this prevents accidents but is no
  security boundary.
- The package brings Chromium along.
