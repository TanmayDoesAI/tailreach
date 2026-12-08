# tailreach

[![CI](https://github.com/TanmayDoesAI/tailreach/actions/workflows/ci.yml/badge.svg)](https://github.com/TanmayDoesAI/tailreach/actions/workflows/ci.yml)

**[Website](https://tailreach.tanmaylabs.me)** · **[Docs](https://tailreach.tanmaylabs.me/docs/getting-started/)**

**Your Mac's screen in any browser, anywhere, over your own Tailscale network.**
Control it from your phone on 5G, or turn a spare laptop, tablet or phone into a second monitor for it.
Nothing to install on the device you're viewing from, no port forwarding, no relay server, no accounts besides your own tailnet.

- **Remote control** from an iPhone, iPad, Android phone or any laptop's browser: touch gestures, trackpad mode, a full keyboard, copy and paste of text both ways.
- **Watch alongside:** while one device controls the Mac, others (yours, or an invited guest's) can watch the same screen, view only.
- **Second screen:** any browser can become an extra display for the Mac. The Mac creates a real virtual monitor the size of that screen; drag windows onto it like a plugged-in one.
- **Fast on bad networks:** hardware H.264 over WebRTC, with its own rate control built for mobile links that drop and come back. It cuts quickly, recovers in a couple of seconds and never builds up lag.
- **Private by design:** traffic never leaves your tailnet. Every request is checked against your Tailscale identity, and there's a device password and passkeys on top.

```
https://devices.<your-tailnet>.ts.net/          → dashboard: every device, online or not
https://devices.<your-tailnet>.ts.net/mac/      → that Mac's screen
https://devices.<your-tailnet>.ts.net/mac2/     → another one
```

## Why Tailscale

[Tailscale](https://tailscale.com) puts your own devices on one private network (a "tailnet"), wherever they are: home Wi-Fi, office, 5G. It's built on WireGuard, and it's free for personal use. tailreach builds on it instead of running a relay server:

- **Reachable from anywhere, nothing exposed.** The Mac joins your tailnet itself (Tailscale is built into the program), so there's no port forwarding and nothing listening on the internet. Devices connect directly when they can, and through Tailscale's encrypted relays when they can't.
- **Identity for free.** Every connection carries the Tailscale user and device it came from. tailreach lets in only you, the account that signed it in, before any password is even asked.
- **Real HTTPS, short names.** MagicDNS gives the Mac a name like `devices.<your-tailnet>.ts.net`, and Tailscale issues it a proper certificate. That's what lets a phone's browser use WebRTC, passkeys and the clipboard.

So the device you view from just needs the Tailscale app, connected to the same account, and a browser.

tailreach is an independent project, not affiliated with Tailscale Inc.

## What works where

| | Status |
|---|---|
| **Mac sharing its screen** | Full: hardware H.264 over WebRTC, touch and keyboard input, clipboard, extended display, lock-screen unlock |
| **Windows or Linux sharing its screen** | Basic: point `--vnc` at a VNC server you run (TightVNC, TigerVNC…). No fast stream or extended display yet |
| **Viewing / being the second screen** | Any modern browser: Safari on iPhone and iPad, Chrome on Android; Chrome, Edge or Firefox on Windows and Linux; Safari, Chrome, Edge or Firefox on a Mac |

A native Windows host (fast stream and extended display) is on the roadmap.

## Get started

You need:

- a Mac on macOS 14 (Sonoma) or newer, with the Xcode Command Line Tools (`xcode-select --install`) and [Go](https://go.dev/dl/);
- a [Tailscale](https://tailscale.com) account, with **MagicDNS** and **HTTPS certificates** switched on in the admin console ([DNS settings](https://login.tailscale.com/admin/dns));
- the Tailscale app on each device you'll view from (phone, tablet, laptop), signed in to the same account.

```sh
git clone https://github.com/TanmayDoesAI/tailreach.git && cd tailreach
make setup
```

**Or with Homebrew** (it fetches Go for the build itself; you still need the Command Line Tools):

```sh
brew install tanmaydoesai/tailreach/tailreach
tailreach setup
```

When a new version is out, the dashboard and `tailreach doctor` say so. Update with `tailreach update` (in a clone: `git pull && make setup`). It upgrades with Homebrew, then runs `tailreach setup`, which signs the new copy so macOS keeps its permissions.

There are no downloads: tailreach is built from source on your own Mac, and `make setup` (or `tailreach setup`) handles the rest. It builds tailreach, signs it with a local identity (so macOS remembers its permissions), and makes it start at login. It finishes with `tailreach doctor`, which checks everything and tells you what's left, with the exact fix for each:

- approving the Tailscale sign-in;
- choosing a device password;
- switching on Screen Recording and Accessibility.

Fix those, run `./tailreach doctor` again until it's happy, then open the link it prints on your phone. In Safari, **Share → Add to Home Screen** gives it an app icon and full screen.

**With a coding agent** (Claude Code, Codex, Cursor…), open it in the cloned folder and say:

> Set up tailreach on this Mac by following SETUP.md. Stop and tell me whenever I need to do something myself.

The agent reads `AGENTS.md` and `SETUP.md`. They tell it never to set your passwords or privacy settings, and never to approve the sign-in for you. The step-by-step version for people is in [`SETUP.md`](SETUP.md) too.

> Installed an earlier version, when it was called `mydevices`? `tailreach setup` (or `make setup`) moves it over: your Tailscale login, password and passkeys stay. macOS asks for Screen Recording and Accessibility once more.

**More computers:** on each one, clone the repo and run:

```sh
make setup FLAGS='--name mac2'              # shown at /mac2/ on the first Mac's dashboard
make setup FLAGS='--name mac2 --via ""'     # or on its own, with its own sign-in
```

With Homebrew, it's `tailreach setup --name mac2` (or `tailreach setup --name mac2 --via ""`).

`tailreach uninstall` stops tailreach and removes its login item (`--all` also deletes its data). With Homebrew, run it before `brew uninstall tailreach`.

## Using it

**On the Mac: the menu-bar icon.** tailreach puts an icon in the menu bar. It's filled while someone is viewing and crossed out while sharing is paused. Its menu shows who's connected (or that it's ready, or waiting for the Tailscale sign-in, with the link), and has:
- **Copy Link**: this Mac's address, to open on your other devices.
- **Pause Sharing:** no one can view this Mac until you resume it, even after a restart. Anyone viewing is disconnected and sees "Sharing is paused on the Mac".
- **Stop Current Session** while someone is connected (like Stop on the panel).
- **Keep Mac Reachable** (see [sleep](#lock-screen-sleep-and-restarts)), your guests, and an update when there is one.
- **Settings…**, **Check Setup…** (`tailreach doctor` in Terminal) and **Hide Menu-Bar Icon**. Hiding it doesn't stop tailreach; `tailreach menubar on` (or `tailreach settings`) brings it back.

**Touch controls.** The ◎/☝︎ button switches between trackpad mode and touch mode.

| Gesture | Trackpad mode (◎) | Touch mode (☝︎) |
|---|---|---|
| One finger | Moves the cursor | Drags at that spot |
| Tap | Click at the cursor | Click at that spot |
| Hold | Starts a drag (or tap, then drag) | Right-click |

In both modes:
- Two-finger tap = right-click, two-finger drag = scroll, pinch = zoom (the view follows the cursor).
- Three-finger swipe up or down = Mission Control / App Exposé; left or right = switch Spaces.
- Three-finger tap = keyboard.

**Toolbar.**
- The ⌘ ⌥ ⌃ ⇧ buttons are sticky: they apply to the next key or click. A hardware keyboard or trackpad on an iPad works directly.
- Keys reach the Mac as real key presses, so app and website shortcuts work (YouTube's Shift+> for speed, Space, J/K/L), and a key held down stays held on the Mac (games, hold-to-repeat). In full screen in Chrome or Edge, the browser's own shortcuts (⌘W, ⌘T, Esc) go to the Mac too; hold Esc to leave full screen. Safari keeps those for itself.
- The toolbar floats over the screen. Drag its ⠿ grip to put it anywhere (it stays there next time), and tap the grip to fold it down to a small button, or open it again.
- To hide the toolbar completely, tap the status pill at the top (ping · fps); tap the pill again to bring it back.
- The full-screen button (desktop browsers, Android, iPad) sits next to **⋯**.
- **Sharper text:** where the browser can play HEVC (recent Safari, Chrome and Edge), the Mac sends HEVC instead of H.264, which keeps text crisper at the same bitrate. When the screen stops moving, a few extra frames with more bits sharpen it further. **⋯ → Video → H.264** switches HEVC off.
- **Sound:** off by default. Switch on **⋯ → Sound** to hear the Mac on this device (over WebRTC; the Mac keeps playing it too). If the browser held it back, tap the screen once.
- **Sending files:** drop files anywhere on the screen, or use **⋯ → Send a file to the Mac**. They're saved in the Mac's Downloads; nothing is ever replaced, and the viewer can't read files on the Mac.
- **More than one display:** pick which one to show in the **⋯** panel. It switches live, and taps, the pointer and the cursor follow it.

## Extended display (Mac)

Use a laptop's, tablet's or phone's browser as a second monitor for the Mac. Open the viewer on that device, tap the extended-display button in the toolbar and start it. The Mac gets a virtual display the size of that screen: drag windows onto it, and the mouse crosses over like a real monitor.

- **Always an extra screen:** the Mac's own display stays the main one. Nothing moves the menu bar, the Dock or your arrangement.
- **Refresh rate:** 30 Hz by default (plenty for documents, and light on the Mac); 60 Hz is a choice in the same panel. Switching while it's on keeps the display and its windows where they are.
- **Where it sits:** drag it to any side in System Settings → Displays → Arrange, and it opens on that side every time after.
- **Closing it:** **Exit** in the viewer closes it right away. If the connection just drops, it stays for 5 minutes so a reconnect finds your windows where you left them (a slightly different screen size on reconnect, say a toolbar showing, keeps the same display).
- **One device controls at a time.** A second device is asked whether to take over or just watch (view only, alongside; up to 4). A device taken over is told so and doesn't fight back. Taking over can also close the extended display.
- **Two second screens at once:** that second device can instead **Use as a second screen**: it gets an extended display of its own, next to whoever has the Mac, and shows only that one. Two devices can do this at once, each with its own capture and its own rate control, so a slow phone never slows a fast laptop. Each device keeps its own display name and side ("Extended display", "Extended display 2"). Each has its own Stop in the Mac's panel.
- **Caveats:**
  - It uses a private macOS API (`CGVirtualDisplay`), so a macOS update can break it.
  - The Mac keeps a small colour-profile file per display size, in the system ColorSync folder.
  - Keep the Mac's lid open.

## Letting someone else in

Let a friend, a colleague or family see (or use) your Mac for a while. They need a free Tailscale account of their own; they never get your password.

1. **Invite them, on the Mac:**
   ```sh
   tailreach invite their-login@example.com                 # 24 hours, they can control it
   tailreach invite their-login@example.com --hours 2 --view-only
   ```
   Or use **Guests** in the settings window (`tailreach settings`). Use the login they sign in to Tailscale with (an e-mail, or `name@github`).
2. **Share the Mac with them in Tailscale:** at [login.tailscale.com/admin/machines](https://login.tailscale.com/admin/machines), open the `devices` machine's **⋯** menu → **Share…**, and send them the link. Sharing a machine works across Tailscale accounts and is free. The invite command prints this step too.
3. **They open the address** the command printed (`https://devices.<tailnet>.ts.net/mac/`) and enter the **invite code** it printed. The code works once and ends with the invite. Run `tailreach invite` again for a new one.

What they get:
- **This Mac only.** They don't see your other devices, can't unlock the Mac (that needs your password), and can't take it away from you while you're using it.
- **View only** (`--view-only`): they see the screen and nothing else. No pointer, keyboard, clipboard, files or extended display. The Mac enforces this, not just their browser, and their viewer shows a **View only** pill.
- **A short session.** Signing in lasts at most 4 hours, and never past the invite. After that they need a new code.
- **You always know.** The "Screen shared" panel names them and says **Guest** (and **view only**), the Mac shows a notification when a guest connects, and invites, sign-ins and sessions go in the audit log.

Invites end by themselves (24 hours unless you say `--hours`, at most 30 days). To end one now: `tailreach invite --remove their-login@example.com`, or **Remove** in the settings window. Anything they have open closes immediately. `tailreach invite --list` shows who's invited. You can also unshare the machine in the Tailscale admin console.

## How it works

```
 phone / tablet / laptop browser
        │  HTTPS with a Tailscale certificate, tailnet only
        ▼
 tailreach --hub        joins your tailnet as "devices"
        │  /mac/ → this Mac        /mac2/ → forwarded over the tailnet
        ▼                               ▼
 tailreach-capture                 tailreach --name mac2
 (ScreenCaptureKit + VideoToolbox)
```

- **One Go binary** embeds Tailscale (`tsnet`). Each machine signs in with your Tailscale account the first time it runs. The machines being shared don't need the Tailscale app.
- **Capture** is a small Swift helper using ScreenCaptureKit and VideoToolbox, in low-latency mode, at the resolution the viewing screen actually displays. It also injects input and shows the "Screen shared" panel.
- **Video** goes over WebRTC (pion). It travels as UDP over the tailnet with a minimal jitter buffer, and Safari decodes it in hardware.
  - Rate control measures the queue directly (a ping every 250 ms) rather than trusting loss reports, which mobile networks distort.
  - Retransmits are rate-limited, so a dip can't turn into a resend storm.
- **Input:** taps, keys and scrolls ride WebRTC data channels. Pointer moves use a channel that never resends, so a lost packet never holds up the next move.
- **Reconnects:** after a network switch (Wi-Fi ↔ 5G), the viewer re-negotiates WebRTC while keeping the last frame on screen. If that fails twice, it falls back to a WebSocket stream decoded with WebCodecs.
- **Still screens cost nothing:** nothing is sent while the screen is still. Once things stop moving, the last frame is re-sent a few times so text sharpens up.
- **Lock screen:** macOS hides the login screen from screen capture, so unlocking goes through the Mac's own Screen Sharing (VNC). It's shown with [noVNC](https://github.com/novnc/noVNC) in `web/viewer/classic/`.

## Security

Every request has to pass all of these layers:

1. **Tailnet only.** Nothing listens on your LAN or the internet, unless you turn on Wi-Fi mode (below, off by default).
2. **Owner only.** Every connection is identified with Tailscale `WhoIs`. Only the Tailscale user who signed the device in gets through (`--allow` adds others), and tagged devices are rejected.
   - The one exception is a guest you invited from the Mac ([Letting someone else in](#letting-someone-else-in)): only their login, only until the invite ends, only this Mac, and only after entering a one-time code (5 wrong codes lock it for 10 minutes).
3. **Device password (set on the Mac).** Each phone, tablet or computer enters it once, then is trusted for 30 days.
   - Trust is tied to that device's Tailscale identity, so a copied cookie doesn't work anywhere else.
   - Five wrong tries lock that device out for 15 minutes and notify the Mac; your other devices can still sign in. 20 wrong tries from all devices together lock everyone out for 15 minutes.
   - Set or reset it in the settings window (`./tailreach settings`) or from a terminal (`./tailreach password`; add `--off` to turn it off).
   - **More than one computer:** the password is the hub's, one for all of them. Signing in on the hub opens every Mac behind it, and those Macs have no password of their own (`tailreach password` there says so).
4. **Sign-in.** Use the device password, or a passkey (Face ID, Touch ID, Windows Hello) as a shortcut.
   - The device password alone signs you in, so a passkey problem never locks you out. Each device is offered its own passkey once, and **Not now** skips it.
   - **Sign out of this device** (in **⋯**, or on the device list) ends the session and forgets the device, so the password is asked again.
   - With no device password set, adding a passkey needs a 6-digit code shown on the Mac.
   - Sessions are HttpOnly, Secure, SameSite=Strict cookies. They expire after 12 h, or after 1 h idle.
5. **Hub pinning.** Devices behind a hub only accept connections from that one hub. The hub's node ID is pinned the first time it connects.
   - The hub pins each device's node the same way, and only ever forwards to that machine. Reinstalled a Mac behind the hub? `tailreach forget NAME` on the hub lets it pair again.
   - The hub shows its own copy of the viewer for every device and forwards only the screen's live connections, without your cookies. A device can't set cookies or run its own page on the hub's address.
6. **Origin checks.** Only pages from your tailnet can open screen sockets, and sign-in requests must come from the hub's own origin.
7. **You see every session.** A **"Screen shared" panel** sits at the top right of the Mac while someone is connected. It shows who and for how long, and has a **Stop** button. The panel is left out of the stream.
   - macOS also shows its screen-recording indicator, and notifications cover new passkeys and trusted devices.
   - Everything is written to `~/Library/Application Support/tailreach/audit.log`.
8. **Settings only on the Mac.** The settings window and the menu-bar icon talk to tailreach over a Unix socket that only your macOS user can open. Nothing about settings is reachable over the network.
9. **Screen and input only.** Viewers can see the screen, point, type, scroll and use the clipboard (secrets copied from password managers are never sent). There is no way to run commands, browse or read files, or start background processes. Two extras: the extended display, which can only add an extra screen, and sending a file, which can only add a new file to Downloads.
10. **One device in control at a time.** Another device has to ask to take over, or can watch alongside, view only (enforced on the Mac; watchers never get the clipboard). The panel counts who's watching.
11. **Stop means stop.** Pressing Stop on the Mac ends the session and refuses reconnects for 2 minutes. **Pause Sharing** in the menu bar refuses every viewer until you resume it.
    - Changing the password, revoking a device or resetting passkeys ends live sessions immediately.

**Update check.** Once a day, each Mac asks GitHub for the number of the latest tailreach release (`api.github.com`, over the normal internet). It's the only request tailreach makes besides Tailscale, and it sends nothing about you or the Mac beyond `tailreach/<version>`. A newer release shows on the dashboard, in `tailreach doctor` and in the log. Turn it off in the settings window, or with `--no-update-check`.

**Permissions (first run on each Mac):** System Settings → Privacy & Security. Allow **Screen Recording** and **Accessibility** for `tailreach`.

Tip: in the Tailscale admin console's access controls, you can also limit which of your devices may reach `tailreach`.

## Wi-Fi mode (opt-in)

For a phone or laptop on the same network that doesn't have Tailscale. Off by default; turn it on at the Mac from the menu-bar icon (**Wi-Fi Mode**) or with `tailreach wifi on` (it needs a device password: on Wi-Fi that password is the only key). The menu shows a QR code to scan with the phone; `tailreach wifi` prints the address and the certificate's fingerprint.

- **The browser warns once** about the certificate: tailreach made it on the Mac. Compare the fingerprint `tailreach wifi` prints if you like, then accept it.
- **Sign in with the device password.** That browser is then trusted for 7 days; see or revoke it with the other trusted devices in settings.
- **Only the screen:** no passkeys, guests, lock-screen unlock or file sending over Wi-Fi. Video goes straight over the local network.
- **Only your network:** it listens only on the Mac's private (home or office) addresses and refuses anything else. 5 wrong passwords lock that address (15 minutes, doubling up to a day), and 20 from the whole network lock Wi-Fi sign-in for 15 minutes. None of this can lock you out over Tailscale.
- `tailreach wifi off` ends it and every Wi-Fi session. Turning the device password off turns it off too. Don't use it on networks you don't trust (cafés, hotels).

## A Mac with no monitor (a Mac mini far away)

tailreach works on a Mac with no display connected: when a viewer starts and the Mac has no display at all, tailreach gives it one, sized to that viewer's screen. macOS makes it the main display (it's the only one). It stays while tailreach runs, and goes as soon as a monitor or an HDMI dummy plug is connected.

For a Mac that is far away, e.g. a Mac mini in a data center:

- **Allow a direct connection:** start tailreach with `--ts-port 41641` (any fixed UDP port), and allow that UDP port in at the firewall in front of the Mac. Without a direct path, Tailscale relays the stream over TCP, which is slower and stalls when packets are lost (the viewer shows **relayed**).
- **On a laptop, use Chrome or Edge:** in full screen, ⌘W, ⌘Q and the other shortcuts go to the Mac, and with **Shared clipboard** (in ⋯, on by default) copy and paste work across both machines (Chrome asks once to allow it).
- **Long distances are fine:** resends and the bitrate follow the measured round trip.
- **Plan for restarts:** tailreach runs only once you're logged in. Turn on automatic login (which needs FileVault off), or keep a way to log in from afar: Tailscale's system service with Screen Sharing.

## Lock screen, sleep and restarts

- **Locked Mac:** your phone shows "Mac is locked". Type the Mac password and it's entered on the real lock screen through the Mac's own Screen Sharing. The fast stream then resumes. Screen Sharing must be on.
  - macOS locks the Mac again as soon as a Screen Sharing session that unlocked it ends. So that connection stays open, idle, while you're viewing, and closes a minute after you leave (or at once when Stop is pressed on the Mac). The Mac then locks itself again.
- **Sleep:** a sleeping Mac drops off Tailscale, and your phone can't reach it. So tailreach keeps the Mac from sleeping by itself while it's plugged in (on for new installs; **Keep Mac Reachable** in the menu-bar icon or settings). The display still sleeps.
  - **Also on Battery** keeps it awake on battery too, until 20% is left.
  - With the lid closed on battery, the Mac sleeps anyway; nothing can prevent that.
  - If the Mac can't be reached at all, the page on your phone says so and what to check (Tailscale on the phone, the Mac awake and online), instead of a browser error.
- **Restart:** with FileVault on, the Mac waits at the disk-unlock screen before anything starts, so no remote tool can reach it. Someone has to type the password there once. After that, tailreach starts on its own if it's installed with `./tailreach install …`. For restarts you plan, `sudo fdesetup authrestart` skips that screen once.

## If something goes wrong

Run `tailreach doctor` (`./tailreach doctor` in a clone). It checks every step and prints the exact fix for whatever isn't right, including the Tailscale sign-in, a phone that isn't on your tailnet yet, macOS permissions and the error from the log if tailreach stopped.

- **The link doesn't open on your phone:** the phone isn't on your tailnet. Open the Tailscale app on it and sign in with the same account as the Mac.
- **Still stuck:** let a coding agent finish it with you. Clone the repo, open it in Claude Code, Codex or Cursor, and say: *"Set up tailreach on this Mac by following SETUP.md. Stop and tell me whenever I need to do something myself."* `AGENTS.md` and `SETUP.md` tell it what it may and may not do for you.
- **A bug:** [open an issue](https://github.com/TanmayDoesAI/tailreach/issues) with what `tailreach doctor` printed (it never prints your password, but take out your tailnet name and e-mail before posting).

## Known limitations

- **Mac only, for the fast stream and the extended display.** Windows and Linux hosts work through VNC for now.
- **Sound is one-way and WebRTC-only:** no microphone from the phone to the Mac, and no sound on the WebSocket fallback.
- **Behind a hub, one sign-in opens every Mac.** That's the design (one hub-wide password): if a Mac needs a sign-in of its own, run it on its own with `--via ""`.
- The extended display depends on a private macOS API (see above).

## Hack on it

| What | Where |
|---|---|
| The command (setup, doctor, install, invite) | `cmd/tailreach/` |
| Remote-screen UI (gestures, toolbar, keys, direct video) | `web/viewer/` |
| Stream, input checks, WebRTC | `internal/server/stream.go`, `rtc.go` |
| Rate control and retransmit limits | `internal/ratectl/` |
| Extended display | `internal/server/vdisplay.go` |
| Screen capture, encoder, sound, input injection (Swift) | `macos/` |
| Passkeys, sessions, guests, audit log | `internal/server/auth.go`, `invites.go`, `security.go` |
| Server, relay, discovery, startup | `internal/server/server.go`, `serve.go` |
| Dashboard / sign-in pages | `web/dashboard/`, `web/login.html` |
| Lock-screen VNC fallback | `web/viewer/classic/`, `web/viewer/novnc/` (upstream noVNC 1.7.0, unmodified) |
| Stream tests on a simulated bad network | `go test ./...`, `tools/streambench` |
| How the stream and its rate control work | [`docs/streaming.md`](docs/streaming.md) |

Edit the UI live without rebuilding:

```sh
go run ./cmd/tailreach --hub --name mac --web-dir ./web   # then just refresh the browser
```

Build:

```sh
make local      # this Mac: tailreach + tailreach-capture
make            # → dist/tailreach-{darwin-arm64,darwin-amd64,linux-amd64,linux-arm64,windows-amd64.exe}
```

On Linux or Windows, point `--vnc` at any VNC server (e.g. `--vnc 127.0.0.1:5901`).

**Debug logging.** Build with `make DEBUG=1 reload` (or `local`, `run`, `all`).

- **What it logs:** stream setup, every WebRTC state change and the network path it took (direct or relayed), rate changes, keyframe requests, the capture helper's settings, and why a request was refused.
- **The viewer logs too,** into the same file, so a phone can be debugged without Safari's inspector.
- **Where:** debug lines are marked `·` in `~/Library/Application Support/tailreach/tailreach.log` (`tail -f` it).
- **Cost:** a normal build doesn't contain any of it (Go build tag, Swift `-D DEBUG_LOG`). Either way, nothing runs while nobody is viewing: the capture helper exits a minute after the last viewer leaves.

`AGENTS.md` lists the rules the code must keep: what a viewer may and may not do, how the capture helper stops, and so on. Read it before changing anything security-related.

## Author

Built by Tanmay ([@TanmayDoesAI](https://github.com/TanmayDoesAI)). Issues and pull requests are welcome.

## License

[Apache License 2.0](LICENSE). Copyright 2026 Tanmay; see [`NOTICE`](NOTICE).

Third-party code: [noVNC](https://github.com/novnc/noVNC) in `web/viewer/novnc/` is MPL-2.0, with its own licence files kept in that folder. The Go dependencies (Tailscale, pion, go-webauthn and others) are fetched through `go.mod` under their own permissive licences (BSD, MIT, Apache-2.0, ISC).
