# How the stream works

This note is for anyone changing the video path. It explains what the code in `internal/server/stream.go` and `rtc.go`, `internal/ratectl/` and the viewer's WebRTC code does, and why. The design target is a phone on 5G, a link that drops and comes back several times a minute, not a steady Wi-Fi line.

## The path

```
ScreenCaptureKit → VideoToolbox H.264 or HEVC (helper, Swift)
      → stdout frames → tailreach (Go)
      → WebRTC over the tailnet (pion) → Safari's hardware decoder → <video>
```

- **Capture** runs at the resolution the viewing screen actually shows. Nothing is sent while the screen is still. When motion stops, the last frame is re-encoded four times at 2.5× the bitrate (the link is idle then), so text sharpens up.
- **Codec:** HEVC when the viewer says it can play it both over WebRTC and with WebCodecs (it checks before connecting), otherwise H.264. It's fixed for the session; ⋯ → Video → H.264 forces H.264.
- **WebRTC** carries the video as UDP over the tailnet, with a minimal jitter buffer on the phone (`jitterBufferTarget = 0`).
- **Sound** (only when the viewer switches it on): ScreenCaptureKit's audio, encoded to Opus in 20 ms packets by AudioToolbox, on its own WebRTC track. None on the WebSocket fallback.
- **Fallback:** if WebRTC can't connect, the same H.264 goes over the WebSocket and is decoded with WebCodecs. The viewer acknowledges each frame's bytes (`fack`); the Mac keeps at most about 250 ms of video unacknowledged (at least 192 KB), and past that holds encoding and steps the bitrate down, so this path doesn't run seconds behind TCP's own queue.
- **Pixel budget:** capture never exceeds 2560×1664 at 60 fps worth of pixels a second (twice the pixels per frame at 30 fps). Past that the low-latency encoder drops frames; 4K at 60 fps loses about one in five on an M2.
- **Stall watchdog:** if WebRTC video keeps arriving but the `<video>` decoder shows nothing for 3 s, the viewer offers a fresh connection.

## Rate control

The encoder's bitrate is set four times a second by `rateCtl` (`ratectl.go`). There's no congestion-control interceptor. pion's GCC estimator is not used: on a jittery mobile path its loss figure read 5–30% on a clean link, and its estimate stayed pinned low.

**Signals**
- **Queue:** the server pings the viewer every 250 ms over the unordered `move` data channel (`sping`/`spong`). Round-trip time minus its recent floor is the standing queue on the path, the main signal. A missing pong for 1.5 s counts as a severe queue.
- **Queue, from transport-cc:** the browser's transport-wide feedback says when each packet arrived, every 50–100 ms. With our send times that is every packet's one-way delay; each feedback's smallest delay, less its recent floor, is a second queue reading, and the larger of the two is used (`twcc.go`). A jump of 150 ms between feedback messages runs the controller at once rather than at its next tick. Only the arrival times are used: pion's congestion control (GCC) stays out.
- **Loss:** from the phone's RTCP receiver reports, counted once per report.

**Behaviour**
- **Cut fast** on a queue (80 ms) or loss (5%): × 0.75, or × 0.25 when severe (300 ms, 15%, or a queue that grew by 150 ms in one sample: capacity just fell a long way).
- **Loss is counted once.** A receiver report that arrives within 1.2 s of a cut, after the queue has drained, is about the overflow that cut already answered, and is ignored.
- **Hold encoding while the path drains.** On a severe queue the server tells the helper `{"t":"hold","ms":600}` (server-only, renewed every tick, lapses by itself) and frames are skipped *before* the encoder until the queue is under 100 ms. Frames made meanwhile would only wait behind the queue; skipped before encoding they cost nothing, since the next frame is coded against the last one sent, so no keyframe is needed after.
- **Remember the last good rate.** When a dip clears, jump straight back to it rather than crawling up from the floor. A jump that immediately fails lowers the remembered rate.
- **Probe gently near the last limit:** × 1.2 per second, × 1.05 near where the last cut happened.
- **Floor and start:** 500 kbit/s floor, 3 Mbit/s start, up to what the viewer asks for (20 Mbit/s by default). A reconnect over a path seen in the last 30 minutes (same viewer; same direct address, peer relay or DERP region) starts at 70% of the rate it last ran clean at (`ratecache.go`, memory only), not at 3 Mbit/s again.

**Pacing.** Each frame's packets leave at 2.5× the encoder's rate (at least 12 Mbit/s, and at least 1.25× what the encoder actually produced over the last 250 ms), after a first 10 packets that go at once (`sendLoop` in `rtc.go`). A typical frame fits in those and leaves the moment it is encoded; a keyframe is spread out instead of landing on the radio or a bottleneck as one burst, where its tail and everything behind it would be dropped. A connection's first keyframe goes unpaced. The produced-rate floor is for the stream's start, where the encoder makes several times its target: paced at the target, that first second queued up 150–230 ms. If frames wait for the pacer longer than 500 ms, that counts as a queue.

**Keyframes are spaced by their airtime.** A keyframe asked for (a PLI, or the viewer's own `kf`) is made only if the last one was at least 300 ms ago *and* at least twice as long ago as it took to send at the current rate. On a slow link a 400 KB keyframe takes about a second to get through; asking for another before then only stacks them up.

**Over a DERP relay** (TCP, shared) the maximum is 8 Mbit/s: anything above what it carries queues inside it, where the loss signal can't see it.

**Retransmits.** Without a limit, every dip ended in a retransmit storm, about 3000 drops a second. `nackLimiter` caps resends: at most two per packet, at least 80 ms apart (or 1.2 round trips, on a far-away Mac), and within 30% of the current bitrate. The controller's own waits stretch the same way: cuts, recoveries and probes wait for a round trip's worth of feedback (`waits` in `ratectl.go`).

## Losses on the direct-video path

Direct video (frames decoded with WebCodecs as they arrive, see `app.js`) handles losses itself, which `<video>` can't do well: libwebrtc holds every frame after a gap until a keyframe.

- **Every frame is tagged** (`frametag.go`) with an SEI message decoders skip: its number, how many reference frames have been sent, and flags (acknowledge me, I repair a loss, nothing refers to me).
- **A gap waits 100 ms** for the missing frame, since frames can arrive out of order while a resend is on its way. A gap of frames nothing refers to needs nothing. Any other gap stops decoding (the last good picture stays, instead of smeared garbage) and the viewer asks for a repair (`lost`, rate limited).
- **LTR (opt-in, `?ltr=1`):** the encoder keeps long-term references. The viewer acknowledges frames once decoded (`lack`, mapped back to the encoder's token), and a loss is repaired with a P-frame that refers to an acknowledged frame: a few KB, where a keyframe is 340–460 KB. Without LTR the repair is a keyframe.
- **While LTR repairs losses,** keyframe requests from the hidden `<video>` are ignored, and after 2 s of healthy direct video the `<video>` gets only keyframes, so the phone decodes the stream once instead of twice. Any decoder trouble switches both back at once.
- **Temporal layers (opt-in, `?ltr=1&layers=1`):** every other frame is one nothing refers to, and while LTR is on, lost packets of those frames aren't resent.

## Text: damage modes and still tiles

- **Damage modes** (`Damage` in `main.swift`): ScreenCaptureKit says which rects each frame changed. Three frames in a row changing over 30% of the screen is motion (video, scrolling, a drag); half a second under 10% is text again. Text gets its sharpening re-encodes after 150 ms still (4 of them); motion waits 300 ms (2 of them), keeping the bits for frames. Debug builds can turn this off with `TAILREACH_OFF=modes` (the old 200 ms, 4 re-encodes).
- **Still tiles (opt-in, `?tiles=1`, direct video only)** (`tiles.go`, `Tiles` in `main.swift`): the frame is a grid of 256-pixel cells. A cell still for 200 ms is sent again as a lossless PNG of the captured pixels, on a reliable `tiles` data channel, and the viewer draws it over the video. Text then reads exactly as on the Mac, in full colour, on any browser and with either codec. Capture is BGRA (sRGB) while tiles are on, and the encoder converts to BT.709.
- **Tiles never crowd out video:** the helper only sends within a credit the server renews four times a second. There is none while the path queues (over 100 ms) or the channel has a backlog; otherwise it is 60% of the rate while video is light and 15% while it is busy. The most recently changed cells go first.
- **A tile never sits over moved content:** every frame carries the cells it changed since the frame before (a second SEI, `tilesTag`), with its capture number. The viewer drops a cell's tile as soon as a frame with a newer change to that cell arrives, before that frame is decoded. A tile older than the newest change it knows of for its cell is never drawn. Cells of frames the encoder drops are carried into the next frame. A frame the viewer never sees could have changed anything, so a gap in frame numbers drops every tile and asks for all of them again (`tiles` `reset`). Debug builds check the dirty rects against the pixels every 15th frame and log any changed cell that had none.

## Resolution follows the bitrate

At 1–3 Mbit/s a full-size Mac screen turns text to mush: the encoder spreads too few bits over too many pixels. Fewer, sharper pixels read better, so, like Parsec and Jump, the capture size drops when the link can only carry a low rate and comes back when it recovers. The policy is `ratectl.Scaler` (`internal/ratectl/scale.go`), run in the same 4×/s loop as the rate controller.

| Step (capture size, of what the viewer asked for) | H.264: down below / back up above | HEVC |
|---|---|---|
| 100% ↔ 75% | 4 / 6 Mbit/s | 2.8 / 4.2 |
| 75% ↔ 50% | 1.5 / 2.5 Mbit/s | 1.05 / 1.75 |

- **Only when the link is the limit.** It steps down only while the rate controller has seen congestion and not yet climbed well past it (`CutAt`). A still screen also sits at a low rate, since nothing proves the link can carry more, and that is no reason to drop pixels.
- **Slow to change, quicker down than up.** Down once the rate has been below a threshold for 2 s (most 5G dips are over sooner, and don't change the size at all). A deep dip goes straight to 50%. Back up one level at a time, after 6 s above the threshold. At least 4 s at any level, so it never flaps. Each change costs a keyframe.
- **Never above what the viewer asked for** (`w`/`h` in `start`), and never under 640 px on the long side.
- **How:** the server sends the helper `{"t":"scale","f":0.75}` (a server-only command: not in `allowedCmds`). The helper changes the size with `SCStream.updateConfiguration`, so capture keeps running. When frames arrive at the new size, the encoder starts a new VideoToolbox session at that size. Its first frame is a keyframe with the new SPS/PPS, which the WebRTC path puts in front of it, and the WebSocket path sends as a new decoder config.
- **The viewer** sizes its canvas from each frame (`<video>` metadata, direct video's decoded frames, or the WebSocket config). Layout, the local cursor and touch input all work in the picture's on-screen size and 0..1 coordinates, so a size change only changes sharpness. The status pill's tooltip says e.g. "75% res".
- **Per stream:** a new stream starts at full size; a restart within one (another display, sound on) keeps the current scale (`start` carries it). Only the WebRTC loop changes it; on the WebSocket fallback it stays where it was.

## Reconnects

A network switch (Wi-Fi ↔ 5G) breaks the WebRTC connection.

- **Re-offer:** on `disconnected` (after 1.5 s) or `failed`, the viewer offers a fresh connection, keeping the last frame on screen with a "reconnecting" note.
- **WebSocket only as a last resort:** after two failed re-offers, video goes to the WebSocket.
- **No stale video:** while WebRTC connects, the server holds WebSocket video back (`rtcFirst`), because over a relay it runs seconds behind.
- **Leaving:** a viewer that leaves says `bye`, so the Mac's "Screen shared" panel clears at once.

## Tried and not used

- **A QP cap at low bitrates** (`MaxAllowedFrameQP`), to keep text from smearing. The low-latency encoder accepts it, but on scrolling text at 2–5 Mbit/s it keeps the cap by dropping frames: 3–4× fewer frames (for example 57 → 16 of 120 for H.264 at 5 Mbit/s), each much larger. Lower resolution (above) reads better at a far higher frame rate.
- **`PrioritizeEncodingSpeedOverQuality`**: refused by the low-latency encoder (-12900). Every encoder property is now set through one helper that logs a refusal.

## How it was measured

- **Unit simulations** in `ratectl_test.go` cover dips, a step down, a path change, a blackout, and still content followed by motion. `SEEDS=1 go test -run Seeds` runs 30 random seeds with 40 ms of jitter, and there should be no slow recoveries. `scale_test.go` covers the resolution steps: dips, recoveries, HEVC, and rates swinging around a threshold (never two changes within 4 s).
- **`tools/streambench`** runs a real WebRTC session through a simulated bad network: rate caps, drops, blackouts, rate changes.
  - **Clean link, Mac plugged in:** 53.7 fps, p95 latency 11 ms, 3 → 20 Mbit/s in 11 s.
  - **Three 5G-style dips and a blackout:** every recovery was back to about 55 fps within 2–3 s. The previous GCC-based controller stayed stuck at about 1 Mbit/s after the first dip.
  - **Power state matters:** on battery, macOS caps capture at about 30 fps, so only compare runs on the same power state.
- **A real phone:** `tools/phonetest/record.py` switches on measurement mode (`vrec.go`), the viewer's own WebRTC receive stats logged on the Mac, and `analyze.py` summarises them per second. The test script:
  - about 70 s of video with one screen switch;
  - about 60 s of normal use;
  - Wi-Fi → mobile data → Wi-Fi.

**Targets**

| | fps (p50) | Time frozen | Other |
|---|---|---|---|
| Wi-Fi | ≥ 55 | under 2% | phone buffer p50 under 60 ms |
| 5G | ≥ 45 | under 5% | every dip recovered within 2 s |
| Network switch | | | live again within 3 s |

## Known costs and next steps

- **Latency spike on a sudden dip.** A dip from a high rate fills the path's buffer once before the cut lands. Latency p99 is about 1 s in the harshest bench, against about 0.3 s for a controller that never leaves 1 Mbit/s.
  - Candidate fix: drop frames before encoding when the probe reads a deep queue.
- **Resolution thresholds are absolute,** not per pixel: a viewer that asked for a small picture is treated like one that asked for a large one. They are a first guess, not yet tuned on a phone.
- **Not tried yet:** FlexFEC for lossy 5G, and a QP cap.
