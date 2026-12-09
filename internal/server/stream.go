package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TanmayDoesAI/tailreach/internal/ratectl"
	"github.com/coder/websocket"
)

// The fast path: H.264 from tailreach-capture (kept warm, see helper.go), relayed to the
// browser's WebCodecs decoder.
//
// browser ⇄ WebSocket ⇄ tailreach ⇄ stdin/stdout ⇄ tailreach-capture (ScreenCaptureKit + VideoToolbox)
//
// Binary messages to the browser are [type][payload] (1 = decoder config, 2 = video).
// Text messages are JSON events. The browser sends JSON commands (input, start, keyframe);
// once WebRTC is up, input arrives on its data channels instead (see rtc.go).

const (
	minBitrate    = 1_000_000 // WebSocket path, and the least a viewer may ask for as its maximum
	rtcMinBitrate = 500_000   // WebRTC path: the encoder's own floor
	rtcStartRate  = 3_000_000 // safe on any 5G; Wi-Fi climbs from here within seconds
	backlogHigh   = 8         // queued frames before we call the link congested (~130 ms at 60 fps)

	// Frames waiting for the WebRTC pacer longer than this count as a queue on the path.
	// A keyframe alone can wait a few hundred ms at a low rate; this is past that.
	paceBacklogCongested = 500

	// A hold (encoding paused while the path is backed up) ends once the queue is under this, ms.
	holdRelease = 100

	// WebSocket fallback: unacknowledged video allowed, as time at the current bitrate (but
	// never under wsInflightMin bytes, one keyframe's worth at a low rate).
	wsInflightMs  = 250
	wsInflightMin = 192 << 10

	// Over a DERP relay (TCP, shared with everyone else using it) the stream's maximum is this.
	derpMaxBitrate = 8_000_000
)

// Commands a browser may send through to the capture helper.
var allowedCmds = map[string]bool{
	"start": true, "kf": true, "abs": true, "rel": true, "btn": true, "click": true,
	"scroll": true, "key": true, "text": true, "media": true, "clip-set": true, "clip-get": true, "diag": true, "resend": true,
	"displays": true,
	"extend":   true, "unextend": true, // handled in the server (vdisplay.go), never sent to the helper
}

// What a view-only guest may send: keeping the stream going, nothing that reaches the
// Mac's input, clipboard, files or displays. Everything else is dropped (deny by default).
var viewOnlyCmds = map[string]bool{
	"kf": true, "resend": true, "ping": true, "spong": true, "bye": true, "vstats": true, "dlog": true, "fack": true,
	"lack": true, "lost": true, "ltr": true, // direct video's loss recovery (frametag.go)
	"tiles": true, // still tiles: resend them all, or stop (tiles.go)
}

// mayForward is forward's first check: may this viewer send command t at all?
func mayForward(t string, viewOnly bool) bool {
	return !viewOnly || viewOnlyCmds[t]
}

func HelperPath() string {
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	return filepath.Join(filepath.Dir(exe), "tailreach-capture")
}

func (a *app) fastAvailable() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := os.Stat(HelperPath())
	return err == nil
}

type outMsg struct {
	typ  websocket.MessageType
	data []byte
	key  bool
}

func (a *app) relayStream(w http.ResponseWriter, r *http.Request) {
	if !a.fastAvailable() {
		http.Error(w, "fast stream not available on this device", http.StatusNotImplemented)
		return
	}
	if streamsBlocked() {
		http.Error(w, blockedReason(), http.StatusLocked)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns:  []string{"*." + a.domain},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1 << 20)

	// One viewer at a time. A different device doesn't silently kick the one that's
	// working (the two would fight, each reconnecting over the other): it is told who has
	// the Mac and asks again with ?take=1 if the person chooses to take over. The same
	// device reconnecting (a network blip, a second tab) just replaces its old stream.
	viewer := a.viewerName(r)
	guest, viewOnly := "", false
	if g := guestOf(r); g != nil {
		guest, viewOnly = g.Login, g.ViewOnly
	}
	// Second screen (?lane=ext): this device shows only its own extended display, alongside
	// whoever has the Mac, with its own capture helper. Owner devices only. Its input
	// reaches the Mac only while its own display is what it captures (secondReady).
	second := r.URL.Query().Get("lane") == "ext" && guest == ""
	lane := ""
	if second {
		lane = "ext:" + viewer
	}
	if r.URL.Query().Get("watch") == "1" { // alongside whoever has the Mac, view only (watch.go)
		a.watchStream(ws, r, viewer, guest)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var kicked atomic.Bool               // another viewer took over: this stream may no longer touch the helper
	var detachNow atomic.Pointer[func()] // set once attached to the helper
	by, release := claimStream(lane, viewer, guest != "", r.URL.Query().Get("take") == "1", func(by string) {
		kicked.Store(true)
		if d := detachNow.Load(); d != nil {
			(*d)()
		}
		go func() { ws.Close(closeTakenOver, by); cancel() }()
	})
	if by != "" {
		_, mine := extendedFor(viewer)
		b, _ := json.Marshal(map[string]any{"t": "busy", "by": by, "extended": extendedOpen(),
			"second": guest == "" && (mine || extSlotsFree())}) // it could be a second screen instead
		ws.Write(r.Context(), websocket.MessageText, b)
		ws.Close(closeBusy, by)
		return
	}
	defer release()
	defer trackSession("stream", viewer, guest, cancel, false)()
	extViewerJoined(viewer)
	defer extViewerLeft(viewer)
	vncViewerJoined()
	defer vncViewerLeft()
	go func() {
		<-ctx.Done()
		if streamsBlocked() { // stopped or paused from the menu bar: say so, so it doesn't retry
			ws.Close(closeStoppedOnMac, blockedReason())
		}
		ws.CloseNow()
	}()
	go a.watchAuth(ctx, r, cancel)

	log.Printf("▶ stream started for %s", viewer)
	a.audit("stream-start", viewer, "")
	if guest != "" { // the person at the Mac always knows a guest is looking
		mode := "can control this Mac"
		if viewOnly {
			mode = "view only"
		}
		a.audit("guest-stream-start", guest, mode)
		notify("Guest connected: "+guest, mode)
		defer a.audit("guest-stream-end", guest, "")
	}
	start := time.Now()
	defer func() {
		log.Printf("■ stream ended for %s after %s", viewer, time.Since(start).Round(time.Second))
		a.audit("stream-end", viewer, time.Since(start).Round(time.Second).String())
	}()

	if debugLog { // the viewer logs too, into this log (see "dlog" below)
		ws.Write(ctx, websocket.MessageText, []byte(`{"t":"debug"}`))
	}

	h, err := warmHelper(lane)
	if err != nil {
		dlog("capture helper failed to start: %v", err)
		ws.Close(websocket.StatusInternalError, "capture helper failed to start")
		return
	}
	toHelper := func(v any) {
		if !kicked.Load() {
			h.send(v)
		}
	}

	out := make(chan outMsg, 256)
	push := func(m outMsg) {
		select {
		case out <- m:
		case <-ctx.Done():
		}
	}
	var (
		bitrate     atomic.Int64
		maxBitrate  atomic.Int64
		congested   atomic.Bool
		drops       atomic.Int64
		sentBytes   atomic.Int64
		holdWS      atomic.Bool  // the viewer is connecting WebRTC: no video on the WebSocket meanwhile
		hevc        atomic.Bool  // the viewer asked for HEVC (it checked it can decode it)
		sound       atomic.Bool  // the viewer turned sound on (WebRTC only)
		ltrWanted   atomic.Bool  // the viewer asked for LTR loss recovery (direct video)
		tilesOn     atomic.Bool  // the viewer asked for lossless still tiles (tiles.go)
		secondReady atomic.Bool  // a second screen: its own display is the one captured
		wsSent      atomic.Int64 // video bytes written to the WebSocket
		wsAcked     atomic.Int64 // ...and acknowledged by the viewer (fack); -1 = it doesn't ack
		scalePct    atomic.Int64 // capture size, % of what the viewer asked for (see ratectl/scale.go)
	)
	scalePct.Store(100)
	wsAcked.Store(-1)
	bitrate.Store(rtcStartRate)
	maxBitrate.Store(20_000_000)

	// WebRTC, once the browser has negotiated it and ICE is connected, carries the video.
	var rtc atomic.Pointer[rtcSession]
	var lastConfig atomic.Pointer[[]byte]
	defer func() {
		if s := rtc.Load(); s != nil {
			s.close()
		}
	}()
	viaRTC := func() *rtcSession {
		if s := rtc.Load(); s != nil && s.connected.Load() {
			return s
		}
		return nil
	}

	// helper → queue, dropping video while the link is congested
	waitKey := false
	detach := h.attach(func(typ byte, buf []byte) {
		if typ == 1 {
			cfg := buf
			lastConfig.Store(&cfg)
		}
		if typ == 5 { // the next frame's LTR token and flags: only the WebRTC path uses them
			if s := viaRTC(); s != nil {
				s.setInfo(buf)
			}
			return
		}
		if typ == 6 { // a lossless still tile: only over WebRTC, and only if the viewer asked
			if s := viaRTC(); s != nil && tilesOn.Load() {
				s.sendTile(buf)
			}
			return
		}
		if typ == 4 { // sound: only ever over WebRTC, and only if the viewer asked
			if s := viaRTC(); s != nil {
				s.writeAudio(buf)
			}
			return
		}
		if s := viaRTC(); s != nil && typ != 3 {
			if typ == 1 {
				s.setConfig(buf)
			} else {
				s.writeFrame(buf) // paced, retransmitted and congestion-controlled by WebRTC
			}
			return
		}
		switch typ {
		case 3: // JSON event
			var ev struct{ T string }
			json.Unmarshal(buf[1:], &ev)
			if ev.T == "clip" && viewOnly {
				return // the Mac's clipboard isn't for view-only guests
			}
			if ev.T == "cursor" {
				if s := viaRTC(); s != nil && s.sendMove(buf[1:]) {
					return // 60 times a second: newest wins, never queued behind anything
				}
			}
			if ev.T == "stop-request" && second { // its own panel's Stop: this second screen only
				log.Printf("■ second screen of %s stopped from the Mac", viewer)
				a.audit("stopped-on-mac", viewer, "second screen")
				h.kill()
				go closeExtended(viewer)
				ws.Close(closeStoppedOnMac, "stopped on the Mac")
				cancel()
				return
			}
			if ev.T == "stop-request" {
				log.Printf("■ stopped from the Mac")
				a.audit("stopped-on-mac", viewer, "")
				blockStreams(stopHold) // the viewer must not simply reconnect
				h.kill()               // Stop pressed on the Mac's panel
				go closeAllExtended()  // and the extended displays go with it
				releaseVNC()           // and a Mac unlocked from the phone locks again
				ws.Close(closeStoppedOnMac, "stopped on the Mac")
				cancel()
				return
			}
			push(outMsg{typ: websocket.MessageText, data: buf[1:]})
		case 1: // decoder config: never dropped
			if holdWS.Load() {
				return // sent again (with a keyframe) if the viewer falls back to the WebSocket
			}
			push(outMsg{typ: websocket.MessageBinary, data: buf})
		case 2:
			if holdWS.Load() {
				return
			}
			key := len(buf) > 1 && buf[1] == 1
			if waitKey && !key {
				drops.Add(1)
				return
			}
			waitKey = false
			if len(out) >= backlogHigh {
				// The network can't keep up: skip ahead to a fresh keyframe at a lower bitrate.
				drops.Add(1)
				waitKey = true
				congested.Store(true)
				br := max(minBitrate, bitrate.Load()*6/10)
				dlog("websocket backlog: skipping to a keyframe at %d kbps", br/1000)
				bitrate.Store(br)
				toHelper(map[string]any{"t": "br", "bps": br})
				toHelper(map[string]any{"t": "kf"})
				return
			}
			push(outMsg{typ: websocket.MessageBinary, data: buf, key: key})
		}
	})
	detachOnce := sync.OnceFunc(detach)
	detachNow.Store(&detachOnce)
	defer detachOnce()
	go func() {
		select {
		case <-h.dead:
			cancel()
		case <-ctx.Done():
		}
	}()

	// queue → browser
	go func() {
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-out:
				wctx, c := context.WithTimeout(ctx, 10*time.Second)
				err := ws.Write(wctx, m.typ, m.data)
				c()
				if err != nil {
					return
				}
				sentBytes.Add(int64(len(m.data)))
				if m.typ == websocket.MessageBinary && len(m.data) > 0 && m.data[0] == 2 {
					wsSent.Add(int64(len(m.data)))
				}
			}
		}
	}()

	// Four times a second on WebRTC: steer the encoder by what the path is doing (see
	// ratectl.go): cut fast on a queue or loss, return to the last good rate as soon as
	// a dip clears.
	var ctlState atomic.Value // map[string]any for the stats line
	go func() {
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		var ctl *ratectl.Controller
		var key string // the viewer's path, for the rate it ran clean at (ratecache.go)
		defer func() {
			if ctl != nil {
				rememberGoodRate(key, ctl.Good)
			}
		}()
		sc := ratectl.NewScaler()
		var cur *rtcSession
		var sent [4]int64          // sentTotal at each of the last four ticks
		var rrSeen int64           // the receiver report last taken into account
		holding := false           // encoding held while the path drains
		var urgentCh chan struct{} // the connection's transport-cc alarm (twcc.go)
		var lastSentBps int64
		for i := 0; ; i++ {
			urgent := false
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-urgentCh:
				urgent = true // a queue jumped between ticks: step now, not up to 250 ms later
				i--           // not a tick: the per-second history stays on ticks
			}
			s := viaRTC()
			if s == nil {
				continue
			}
			if s != cur { // a new connection (maybe a new network): fresh sent history
				cur = s
				urgentCh = s.urgent
				for j := range sent {
					sent[j] = s.sentTotal.Load()
				}
				if ctl != nil {
					rememberGoodRate(key, ctl.Good)
				}
				if k := a.rateKey(ctx, viewer, r.RemoteAddr); ctl == nil || k != key {
					// First connection, or a new path: start where this path last ran clean.
					key = k
					start := min(maxBitrate.Load(), startRateFor(key))
					if debugOff("startrate") {
						start = rtcStartRate
					}
					ctl = ratectl.New(rtcMinBitrate, maxBitrate.Load(), start)
					dlog("rate control starts at %d kbps", start/1000)
					bitrate.Store(start)
					toHelper(map[string]any{"t": "br", "bps": start})
				}
			}
			if i%8 == 0 && ctl.Good > 0 {
				rememberGoodRate(key, ctl.Good)
			}
			total := s.sentTotal.Load()
			sentBps := lastSentBps
			if !urgent {
				sentBps = (total - sent[i%4]) * 8 // over the last second
				sent[i%4] = total
				lastSentBps = sentBps
			}
			ctl.Max = maxBitrate.Load()
			if strings.Contains(key, "|relay|") {
				ctl.Max = min(ctl.Max, derpMaxBitrate) // a TCP relay: less to queue in it
			}
			q, loss := s.queueMs(), s.newLoss(&rrSeen)
			if b := s.paceBacklogMs(); b > paceBacklogCongested && b > q {
				q = b // frames are waiting on our side faster than they can go: as good as a queue on the path
			}
			br := ctl.Step(ratectl.Sample{Now: time.Now(), QueueMs: q, Loss: loss, SentBps: sentBps, RTTMs: s.baseRTT.Load()})
			if debugLog && i%4 == 0 && !urgent {
				dlog("ctl: queue %d ms, loss %.1f%%, base rtt %d ms, sent %d kbps → rate %d kbps (good %d)",
					q, loss*100, s.baseRTT.Load(), sentBps/1000, br/1000, ctl.Good/1000)
			}
			s.rateBps.Store(br)
			// A deep queue (or no probe replies at all): hold off encoding until it drains.
			// Frames made now would only wait behind it and arrive late; skipped before the
			// encoder they cost nothing (see hold in main.swift). Renewed every tick, it
			// lapses by itself if this loop stops.
			if debugOff("hold") {
				// comparing runs without holds (debug builds only)
			} else if ctl.Severe || (holding && q > holdRelease) {
				holding = true
				toHelper(map[string]any{"t": "hold", "ms": 600})
			} else if holding {
				holding = false
				dlog("hold over (queue %d ms)", q)
				toHelper(map[string]any{"t": "hold", "ms": 0})
			}
			// Still tiles may use what video leaves of the rate, while the path is clear.
			if b, open := s.tilesBuffered(); tilesOn.Load() && open && !urgent {
				credit := 0
				if !holding {
					credit = tileCredit(br, sentBps, q, b, 250)
				}
				toHelper(map[string]any{"t": "tilecredit", "bytes": credit})
			}
			ctlState.Store(map[string]any{"q": q, "loss": loss, "good": ctl.Good, "cutAt": ctl.CutAt, "sentBps": sentBps})
			if d := br - bitrate.Load(); d > br/20 || -d > br/20 {
				dlog("rate %d → %d kbps (queue %d ms, loss %.0f%%, sent %d kbps, last good %d kbps)",
					bitrate.Load()/1000, br/1000, q, loss*100, sentBps/1000, ctl.Good/1000)
				bitrate.Store(br)
				toHelper(map[string]any{"t": "br", "bps": br})
			}
			// Low bitrate: fewer pixels, so text stays readable. Only once the link has
			// shown a limit (CutAt): a still screen also sits at a low rate.
			sc.HEVC = hevc.Load()
			if pct := int64(sc.Step(time.Now(), br, ctl.CutAt > 0)*100 + 0.5); pct != scalePct.Load() {
				dlog("capture scale %d%% → %d%% at %d kbps", scalePct.Load(), pct, br/1000)
				scalePct.Store(pct)
				toHelper(map[string]any{"t": "scale", "f": float64(pct) / 100})
			}
		}
	}()

	// WebSocket fallback: keep at most about a round trip of video unacknowledged. TCP hides
	// its own queue, so without acks a slow link only showed up once eight frames had piled
	// up on our side, seconds behind. Past the limit, encoding holds (as on WebRTC) and the
	// bitrate steps down; viewers that don't ack keep the old backlog check only.
	go func() {
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		holding := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			acked := wsAcked.Load()
			if acked < 0 || viaRTC() != nil || holdWS.Load() {
				continue
			}
			inflight := wsSent.Load() - acked
			limit := max(wsInflightMin, bitrate.Load()/8*wsInflightMs/1000)
			switch {
			case inflight > limit:
				if !holding {
					dlog("websocket: %d KB unacknowledged, holding encoding", inflight>>10)
					congested.Store(true)
					br := max(minBitrate, bitrate.Load()*3/4)
					bitrate.Store(br)
					toHelper(map[string]any{"t": "br", "bps": br})
				}
				holding = true
				toHelper(map[string]any{"t": "hold", "ms": 300})
			case holding && inflight < limit/2:
				holding = false
				toHelper(map[string]any{"t": "hold", "ms": 0})
			}
		}
	}()

	// Every second: report stats; after a calm stretch, nudge the bitrate back up.
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		calm := 0
		path := a.connPath(ctx, r.RemoteAddr)
		for i := 1; ; i++ {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if s := viaRTC(); s != nil {
				sentBytes.Add(s.sentBytes.Swap(0))
			} else if congested.Swap(false) {
				calm = 0
			} else if calm++; calm >= 3 && bitrate.Load() < maxBitrate.Load() {
				br := min(maxBitrate.Load(), bitrate.Load()*115/100)
				bitrate.Store(br)
				toHelper(map[string]any{"t": "br", "bps": br})
			}
			if i%5 == 0 {
				path = a.connPath(ctx, r.RemoteAddr)
			}
			stats, _ := json.Marshal(map[string]any{
				"t": "stats", "br": bitrate.Load(), "kbps": sentBytes.Swap(0) * 8 / 1000, "drops": drops.Swap(0), "path": path,
				"rtc":   viaRTC() != nil,
				"rec":   recordingViewer(),
				"ctl":   ctlState.Load(),
				"scale": float64(scalePct.Load()) / 100,
			})
			if recordingViewer() {
				var m map[string]any
				json.Unmarshal(stats, &m)
				writeViewerRec("mac", m)
			}
			select {
			case out <- outMsg{typ: websocket.MessageText, data: stats}:
			default:
			}
		}
	}()

	// One input command, from the WebSocket or a data channel. "start" and WebRTC
	// negotiation only come over the WebSocket, handled below.
	forward := func(c map[string]any, reply func([]byte)) {
		if kicked.Load() {
			return
		}
		t, _ := c["t"].(string)
		if !mayForward(t, viewOnly) {
			return // view-only guest: no input, clipboard, files or displays
		}
		if second && !secondReady.Load() && !viewOnlyCmds[t] && t != "extend" && t != "unextend" && t != "displays" {
			return // a second screen whose display isn't shown (yet): its input would land elsewhere
		}
		switch {
		case t == "spong": // reply to the rate controller's path probe (rtc.go probeLoop)
			if s := rtc.Load(); s != nil {
				if at, ok := c["at"].(float64); ok {
					s.pong(at)
				}
			}
		case t == "fack": // the viewer has this many WebSocket video bytes (see wsHold below)
			if b, ok := c["b"].(float64); ok {
				wsAcked.Store(int64(b))
			}
		case t == "lack": // direct video decoded this frame: the encoder may refer to it (LTR)
			if s := viaRTC(); s != nil {
				if ts, ok := c["ts"].(float64); ok {
					if tok, ok := s.ltrToken(uint32(ts)); ok {
						toHelper(map[string]any{"t": "ltrack", "tok": tok})
					}
				}
			}
		case t == "lost": // direct video lost a frame for good: repair it
			if s := viaRTC(); s != nil && s.refreshDue() {
				if ltrWanted.Load() {
					toHelper(map[string]any{"t": "ltrfix"}) // a small P-frame, from a frame it has
				} else if s.keyframeDue() {
					toHelper(map[string]any{"t": "kf"})
				}
			}
		case t == "ltr": // direct video is (or no longer is) repairing losses itself
			if s := viaRTC(); s != nil {
				on, _ := c["on"].(bool)
				s.ltrOn.Store(on && ltrWanted.Load())
				dlog("viewer repairs losses itself: %v", s.ltrOn.Load())
			}
		case t == "tiles": // still tiles: the viewer lost track (send them all again), or stopped drawing them
			if !tilesOn.Load() {
				return
			}
			if on, ok := c["on"].(bool); ok && !on {
				tilesOn.Store(false)
				toHelper(map[string]any{"t": "tiles", "on": false})
			} else if c["reset"] == true {
				toHelper(map[string]any{"t": "tilereset"})
			}
		case t == "bye": // the viewer is leaving (page hidden or closed): end now, not at a timeout
			dlog("viewer said bye")
			cancel()
		case t == "dlog" && debugLog: // the viewer's own debug lines (debug builds only)
			if s, ok := c["s"].(string); ok {
				log.Printf("· [viewer] %.300s", s)
			}
		case t == "ping":
			c["t"] = "pong"
			b, _ := json.Marshal(c)
			reply(b)
		case t == "vstats": // the phone's own receive stats, only while recording (vrec.go)
			writeViewerRec("phone", c)
		case t == "extend": // make a virtual second display sized to this browser (vdisplay.go)
			// cw x ch (CSS pixels) and dpr pick the size and Retina; w x h (pixels) is an older viewer's ask.
			num := func(k string) float64 { v, _ := c[k].(float64); return v }
			size := extSizeFor(num("w"), num("h"), num("cw"), num("ch"), num("dpr"))
			hz := num("hz")
			go func() {
				if second {
					secondReady.Store(false) // its display may be replaced: no input until it's shown again
				}
				id, retina, err := extendDisplay(viewer, size, hz)
				// The size the desktop measures (points), for the panel.
				ev := map[string]any{"t": "extended", "id": id, "retina": retina, "w": size.w, "h": size.h,
					"name": extNameFor(viewer)} // which display is this device's
				if retina {
					ev["w"], ev["h"] = size.w/2, size.h/2
				}
				if err != nil {
					log.Printf("extend: %v", err)
					ev = map[string]any{"t": "extended", "error": err.Error()}
				}
				b, _ := json.Marshal(ev)
				reply(b)
			}()
		case t == "unextend":
			go func() {
				ev := map[string]any{"t": "extended", "id": 0}
				closeFn := func() error { return closeExtended(viewer) }
				if !second { // the Mac's own lane: every display not in use as a second screen
					closeFn = func() error { return closeExtendedExcept(secondScreens()...) }
				} else {
					secondReady.Store(false)
				}
				if err := closeFn(); err != nil {
					ev["note"] = err.Error()
				}
				b, _ := json.Marshal(ev)
				reply(b)
			}()
		case allowedCmds[t] && t != "start":
			delete(c, "ask") // diag's "ask" (permission prompts) is for `tailreach doctor` only
			limit := 4096
			if t == "clip-set" {
				limit = 256 << 10
			}
			if s, ok := c["s"].(string); ok && len(s) > limit {
				return
			}
			if s := viaRTC(); t == "kf" && s != nil && !s.keyframeDue() {
				return // one is on its way, or the link is still busy with the last one
			}
			toHelper(c)
		}
	}
	onInput := func(msg []byte, reply func([]byte)) {
		var c map[string]any
		if ctx.Err() == nil && json.Unmarshal(msg, &c) == nil {
			forward(c, reply)
		}
	}
	replyWS := func(b []byte) {
		select {
		case out <- outMsg{typ: websocket.MessageText, data: b}:
		default:
		}
	}
	go a.warnBeforeSignOut(ctx, r, replyWS)

	// browser → helper
	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			var ce websocket.CloseError
			if !errors.As(err, &ce) && ctx.Err() == nil {
				log.Printf("stream read: %v", err)
			}
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		var c map[string]any
		if json.Unmarshal(data, &c) != nil {
			continue
		}
		t, _ := c["t"].(string)
		switch {
		case t == "rtc-offer":
			dlog("webrtc offer from the viewer")
			sdp, _ := c["sdp"].(string)
			if old := rtc.Swap(nil); old != nil {
				old.close()
			}
			lanLocal := "" // Wi-Fi mode: media over the LAN address the page came in on
			if p := lanPeerOf(r); p != nil {
				lanLocal = p.local
			}
			sess, answer, err := a.newRTC(lanLocal, sdp, hevc.Load(), sound.Load(),
				func() { toHelper(map[string]any{"t": "kf"}) },
				func() { // connected: switch video over with a fresh keyframe (SPS/PPS in front)
					if cfg := lastConfig.Load(); cfg != nil {
						if s := rtc.Load(); s != nil {
							s.setConfig(*cfg)
						}
					}
					toHelper(map[string]any{"t": "kf"})
					log.Printf("▶ %s: video over WebRTC", viewer)
				},
				func() { // failed: back to the WebSocket
					dlog("webrtc down: video goes back to the WebSocket while the stream lasts")
					toHelper(map[string]any{"t": "resend"})
					push(outMsg{typ: websocket.MessageText, data: jsonMsg(map[string]any{"t": "rtc-failed"})})
				}, onInput)
			if err != nil {
				log.Printf("webrtc: %v", err)
				push(outMsg{typ: websocket.MessageText, data: jsonMsg(map[string]any{"t": "rtc-failed"})})
				continue
			}
			sess.rateBps.Store(bitrate.Load()) // the pacer's rate until the controller's first step
			rtc.Store(sess)
			push(outMsg{typ: websocket.MessageText, data: jsonMsg(map[string]any{"t": "rtc-answer", "sdp": answer})})
		case t == "rtc-off":
			dlog("viewer turned WebRTC off: video on the WebSocket")
			holdWS.Store(false)
			if old := rtc.Swap(nil); old != nil {
				old.close()
			}
			toHelper(map[string]any{"t": "resend"}) // WebSocket decoder needs config + keyframe again
		case t == "start":
			first, _ := c["rtcFirst"].(bool)
			holdWS.Store(first)
			delete(c, "rtcFirst")
			if c["codec"] != "hevc" {
				delete(c, "codec")
			}
			hevc.Store(c["codec"] == "hevc")
			if c["audio"] != true {
				delete(c, "audio")
			}
			if c["ltr"] != true {
				delete(c, "ltr")
			}
			if c["layers"] != true {
				delete(c, "layers")
			}
			if c["tiles"] != true {
				delete(c, "tiles")
			}
			ltrWanted.Store(c["ltr"] == true)
			tilesOn.Store(c["tiles"] == true)
			sound.Store(c["audio"] == true)
			if mb, ok := c["maxbr"].(float64); ok && mb >= minBitrate {
				maxBitrate.Store(min(int64(mb), 50_000_000))
			}
			if second {
				// Only ever its own display, never a fallback to another one.
				id, ok := extendedFor(viewer)
				if d, _ := c["display"].(float64); !ok || uint32(d) != id {
					secondReady.Store(false)
					dlog("second screen: start for display %v refused (its own: %d)", c["display"], id)
					continue
				}
				c["only"] = true
				delete(c, "audio")
				sound.Store(false)
				secondReady.Store(true)
			} else {
				delete(c, "only")
				// A Mac with no display of its own (a Mac mini with no monitor) gets one
				// sized to this viewer's screen first (headless.go).
				cw, _ := c["cw"].(float64)
				ch, _ := c["ch"].(float64)
				ensureHeadless(cw, ch)
			}
			delete(c, "cw")
			delete(c, "ch")
			if d, _ := c["display"].(float64); d > 0 {
				if hz, ok := extendedByID(uint32(d)); ok {
					c["fps"] = hz // the display's own rate, whatever the viewer asked
					maxBitrate.Store(min(maxBitrate.Load(), extMaxBitrate(hz)))
				}
			}
			c["br"] = min(bitrate.Load(), maxBitrate.Load())
			c["scale"] = float64(scalePct.Load()) / 100 // a restart keeps the current scale
			c["viewer"] = viewer
			if second {
				c["viewer"] = viewer + " · second screen"
				c["second"] = true // its panel sits below the other one
			} else {
				delete(c, "second")
			}
			delete(c, "guest") // only ever set here, never by the viewer
			delete(c, "nomodes")
			if debugOff("modes") {
				c["nomodes"] = true // refine timing from before damage modes (debug builds only)
			}
			delete(c, "viewOnly")
			if guest != "" { // the Mac's panel names the guest
				c["guest"], c["viewOnly"] = guest, viewOnly
			}
			dlog("start: %vx%v at %v fps, display %v, max %d kbps, WebRTC first %v",
				c["w"], c["h"], c["fps"], c["display"], maxBitrate.Load()/1000, first)
			toHelper(c)
		default:
			forward(c, replyWS)
		}
	}
}

// secondScreens are the devices using the Mac as a second screen right now.
func secondScreens() []string {
	streamReg.Lock()
	defer streamReg.Unlock()
	var out []string
	for _, s := range streamReg.m {
		if strings.HasPrefix(s.lane, "ext:") {
			out = append(out, s.viewer)
		}
	}
	return out
}

// viewerName is the tailnet device on the other end (as forwarded by the hub, if any).
// A guest is named by their login too, so logs, the settings window and "in use" say so.
func (a *app) viewerName(r *http.Request) string {
	if p := lanPeerOf(r); p != nil { // Wi-Fi mode: no tailnet name, never a hub header
		return "Wi-Fi browser at " + p.ip
	}
	if v := r.Header.Get("X-Tailreach-Viewer"); v != "" && a.auth2 == nil && a.fromHub(r) {
		return v
	}
	name := "unknown device"
	if a.lc != nil || a.whoIsFn != nil { // neither only in tests
		if wi, err := a.whoIs(r.Context(), r.RemoteAddr); err == nil && wi.Node != nil {
			name = wi.Node.ComputedName
		}
	}
	if g := guestOf(r); g != nil {
		return "guest " + g.Login + " (" + name + ")"
	}
	return name
}

// notify shows a macOS notification on this machine.
func notify(title, body string) {
	if runtime.GOOS != "darwin" {
		return
	}
	q := func(s string) string { return strings.NewReplacer(`\`, ``, `"`, ``).Replace(s) }
	exec.Command("osascript", "-e", `display notification "`+q(body)+`" with title "tailreach" subtitle "`+q(title)+`"`).Start()
}

// Stop on the Mac's panel ends the session and refuses new ones for a while, so the
// viewer can't just reconnect. The viewer is told why and stops retrying.
const (
	closeStoppedOnMac websocket.StatusCode = 4001
	closeBusy         websocket.StatusCode = 4002 // another device has the Mac: asks before taking over
	closeTakenOver    websocket.StatusCode = 4003 // another device took over; the reason is its name
	stopHold                               = 2 * time.Minute
)

var (
	streamBlock   atomic.Int64 // unix nanos until which new streams are refused
	sharingPaused atomic.Bool  // Pause sharing (menu bar): refused until resumed, saved in security.json
)

func blockStreams(d time.Duration) { streamBlock.Store(time.Now().Add(d).UnixNano()) }
func streamsBlocked() bool {
	return sharingPaused.Load() || time.Now().UnixNano() < streamBlock.Load()
}

// blockedReason is what the viewer is told when it's refused (it shows "paused" differently).
func blockedReason() string {
	if sharingPaused.Load() {
		return "paused on the Mac"
	}
	return "stopped on the Mac"
}

// endStreams ends what's open after Stop or Pause in the menu bar, like the panel's Stop.
// Each stream sees streamsBlocked and closes with closeStoppedOnMac, so it doesn't reconnect.
func endStreams() {
	stopAllSessions() // also locks a Mac unlocked from the phone again
	go closeAllExtended()
}

// watchAuth re-checks the viewer's sign-in while a stream is open: a session that
// expires, is signed out or revoked (or whose device trust is revoked) ends the stream.
// Each check also counts as activity, so a long session in use doesn't idle out.
func (a *app) watchAuth(ctx context.Context, r *http.Request, cancel func()) {
	if a.auth2 == nil {
		return // agent behind a hub: the hub signs viewers in
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !a.stillSignedIn(r) {
			log.Printf("■ stream ended: sign-in no longer valid")
			cancel()
			return
		}
	}
}

// warnBeforeSignOut tells the viewer 10 minutes before its session runs out (12 h, or a
// guest's end), so a long second-screen session doesn't just stop without warning.
func (a *app) warnBeforeSignOut(ctx context.Context, r *http.Request, reply func([]byte)) {
	if a.auth2 == nil {
		return // behind a hub: the hub's session isn't known here
	}
	end := a.auth2.expiresAt(r)
	if end.IsZero() {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(max(0, time.Until(end)-10*time.Minute)):
	}
	b, _ := json.Marshal(map[string]any{"t": "expiring", "at": end.UnixMilli()})
	reply(b)
}

// stillSignedIn re-checks a request's sign-in: the owner's password trust and session, or
// a guest's invite (removed, ended or changed means out) and their own session.
func (a *app) stillSignedIn(r *http.Request) bool {
	if p := lanPeerOf(r); p != nil { // Wi-Fi mode: still on, and this browser still trusted
		_, ok := a.sec.lanTrustValid(p.trust)
		return ok && lanState.on.Load()
	}
	if g := guestOf(r); g != nil {
		inv, ok := a.invites.get(g.Login)
		return ok && inv.ViewOnly == g.ViewOnly && a.auth2.validFor(r, g.Login)
	}
	return a.passwordOK(r) && a.auth2.valid(r)
}

// The streams open right now, so a second device can be told about the first instead of
// kicking it.
var streamReg struct {
	sync.Mutex
	next int
	m    map[int]regStream
}

type regStream struct {
	lane   string // "" for the Mac's own screens, "ext:<device>" for a second screen
	viewer string
	guest  bool
	kick   func(by string)
}

// claimStream registers a stream unless a different device already has the Mac (and this
// isn't a takeover), in which case it returns that device's name. A guest can never take
// the Mac from the owner. Checking, kicking the old streams and registering happen under
// one lock, so two devices connecting at once can't both end up registered.
//
// Lanes are separate: a device's second screen (lane "ext:<device>") is only ever its own,
// and never stands in the way of whoever has the Mac's own screens (lane "").
func claimStream(lane, viewer string, guest, take bool, kick func(string)) (busyBy string, release func()) {
	streamReg.Lock()
	defer streamReg.Unlock()
	for _, s := range streamReg.m {
		if s.lane == lane && s.viewer != viewer && (!take || guest && !s.guest) {
			return s.viewer, nil
		}
	}
	for _, s := range streamReg.m {
		if s.lane == lane {
			s.kick(viewer) // only flags, detaches and closes in the background: never takes this lock
		}
	}
	if streamReg.m == nil {
		streamReg.m = map[int]regStream{}
	}
	streamReg.next++
	id := streamReg.next
	streamReg.m[id] = regStream{lane, viewer, guest, kick}
	return "", func() {
		streamReg.Lock()
		delete(streamReg.m, id)
		streamReg.Unlock()
	}
}
