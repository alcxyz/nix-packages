# agent-screen

Gives a coding agent a screen of its own, with a browser, a mouse, a keyboard,
pictures and recordings. Nothing of it shows on the desktop of the person at
the computer, and several agents can each have one.

```sh
agent-screen open https://example.org   # starts the screen, waits for the window
agent-screen shot page.png
agent-screen drag 140 230 460 250
agent-screen click 200 400
agent-screen type 'some text'
agent-screen key ctrl+a Delete
agent-screen open python3 app.py        # any program from your PATH
agent-screen windows                    # title, size and place of each
agent-screen record start
agent-screen record stop demo.mp4
agent-screen stop
```

`agent-screen -help` lists the rest. Positions are pixels in the picture that
`shot` takes. Each T3 Code thread, or else Claude Code or Codex session, gets
its own screen. `-name` picks another one, for example for a helper agent.

## What it keeps apart

The screen is a headless [sway](https://swaywm.org) that draws on the
processor, in a systemd user service of its own. Inside it:

- There are no graphics cards, sound or input devices, and none of the
  desktop's sockets: no display, sound server or message bus. The mouse is
  one that only this screen's sway knows.
- Programs get new settings and caches (`XDG_CONFIG_HOME`, `XDG_CACHE_HOME`),
  and the profiles of the usual browsers and Thunderbird look empty. Otherwise a browser would hand its page
  to the one on the desktop, or open the owner's signed-in profile.
- Sway's message bus starts no services, so there is no keyring and there are
  no notifications or portals.

Files, network and the rest of the caller's environment are the usual ones.
This prevents accidents. It is not a boundary against a program that means
harm.

## Limits

A screen stops after 30 minutes without use (`-idle`) or with
`agent-screen stop`. A recording ends after 5 minutes. Pages have no WebGL
unless `-webgl` starts the browser, which Chromium advises against for pages
one does not trust. The host can set these
in `~/.config/agent-screen/config.json`:

| Setting | Default | Meaning |
| --- | --- | --- |
| `busyFile` | none | No new screen starts while this file exists, such as during a game |
| `screens` | 3 | Screens at once |
| `memoryMax` | `4G` | Memory of one screen with its programs |
| `cpuQuota` | `400%` | Processor time of one screen, here four cores |

## Tests

`go test` runs a real screen if the programs it needs are there. They are in
the package's build.
