// tailreach — the viewer.
// Hardware H.264 from the Mac → WebRTC <video> (or WebSocket → WebCodecs → <canvas>).
// Touch, mouse and keyboard go back as small JSON messages, on WebRTC data channels
// when they're open and the WebSocket otherwise.
'use strict';

// ---------- settings you might want to tweak ----------
const PRESETS = {
  saver: { maxSide: 1280, maxbr: 3_000_000 },
  auto:  { maxSide: 2560, maxbr: 20_000_000 },
  crisp: { maxSide: 3840, maxbr: 40_000_000 },
};
const TAP_MS = 250;          // max duration of a tap
const LONG_PRESS_MS = 420;   // hold this long to start a drag (trackpad) / right-click (touch)
const MOVE_SLOP = 8;         // px of movement before a touch counts as a move
const SCROLL_GAIN = 1.6;

// ---------- small helpers ----------
const $ = (s) => document.querySelector(s);
const store = {
  get(k, d) { try { const v = localStorage.getItem('md.' + k); return v === null ? d : JSON.parse(v); } catch { return d; } },
  set(k, v) { try { localStorage.setItem('md.' + k, JSON.stringify(v)); } catch {} },
};
const settings = {
  quality: store.get('quality', 'auto'),
  fps: store.get('fps', 60),
  speed: store.get('speed', 1.4),
  natural: store.get('natural', true),
  mode: store.get('mode', 'trackpad'),   // 'trackpad' | 'touch'
  display: store.get('display', 0),      // the Mac's display to show; 0 = its main one
  extHz: store.get('extHz', 30),         // refresh rate asked of the extended display: 30 is plenty and costs the Mac less
  barAt: store.get('barAt', null),       // where the toolbar floats: its centre as fractions of the screen; null = bottom centre
  barMini: store.get('barMini', false),  // folded down to just its grip
  codec: store.get('codec', 'auto'),     // 'auto' = HEVC when this browser can play it, else H.264
  audio: store.get('audio', false),      // the Mac's sound: off unless switched on (WebRTC only)
  direct: store.get('direct', true),     // direct video: decode WebRTC frames ourselves, skipping the jitter buffer
  keySet: store.get('keySet', 'edit'),   // the extra keys row: 'edit' (⌘C, ⌘V…) or 'code' (esc, ⌃C, |, ~…)
  clipSync: store.get('clipSync', true), // on a computer: the clipboard follows you both ways (clipShared below)
};
document.body.classList.toggle('bar-mini', settings.barMini);
document.body.classList.toggle('keys-code', settings.keySet === 'code');

const canvas = $('#screen');
const ctx2d = canvas.getContext('2d', { alpha: false, desynchronized: true });
const surface = $('#surface');

let ws = null;
let caps = {};
let locked = false;
let decoder = null;
let waitKey = true;
let retry = 0;
let stopped = false;   // Stop was pressed on the Mac: don't reconnect until asked
let wakeLock = null;
const stats = { frames: 0, fps: 0, rtt: 0, kbps: 0, scale: 1 };

// ---------- connection ----------
let hasFrame = false;   // once we've shown the screen, reconnects keep it up instead of a splash

function setState(state, text) {
  if (state === 'connecting' && hasFrame) {
    document.body.classList.add('stale');   // last frame stays; the pill says what's happening
    $('#statusText').textContent = text;
    return;
  }
  document.body.classList.remove('stale');
  document.body.dataset.state = state;   // 'off' | 'connecting' | 'on'
  $('#splashText').textContent = text;
  $('#statusText').textContent = text;
}

let lostSince = 0, retryTimer = 0;   // when the connection dropped (while it's retried), and the next try

// Still failing after half a minute: say why it might be, instead of "Reconnecting" forever,
// on the full screen (not just the pill over the last picture), with a button to try now.
const unreachable = () => lostSince && performance.now() - lostSince > 30000;
function reconnectText() {
  if (!unreachable()) return retry ? 'Reconnecting' : 'Connecting';
  hasFrame = false;
  return 'Can’t reach your Mac. Is it awake, and is Tailscale connected on this device? Still trying…';
}

// A button on the splash that connects again right away.
function retryButton(label, again = connect) {
  splashAction(label, '');
  const a = $('#splashAction');
  a.onclick = (e) => {
    e.preventDefault();
    a.classList.add('hidden');
    a.onclick = null;
    stopped = false;
    retry = 0;
    clearTimeout(retryTimer);
    again();
  };
}

function splashAction(label, href) {
  const a = $('#splashAction');
  a.textContent = label;
  a.href = href;
  a.classList.remove('hidden');
}

async function boot() {
  if (!('VideoDecoder' in window)) {
    setState('off', 'This browser can’t decode video streams.');
    splashAction('Use classic (VNC) mode', 'classic/');
    return;
  }
  try {
    caps = await (await fetch('caps', { cache: 'no-store' })).json();
    $('#macUser').textContent = caps.user;
    $('#macUserField').value = caps.user;
    document.title = `${caps.name} · tailreach`;
    if (caps.guest) markGuest();
    if (!caps.fast) {
      if (caps.guest) return setState('off', 'This Mac can’t share its screen right now.');   // classic (VNC) isn't for guests
      location.replace('classic/'); return;
    }
  } catch {
    setState('off', 'Can’t reach this device.');
    return setTimeout(boot, 3000);
  }
  hevc = settings.codec === 'auto' && await canHevc();
  directCfg = await directConfig();
  markDirect();
  connect();
}

// HEVC carries sharper text than H.264 at the same bitrate. Used only when this browser
// can play it both ways the video may come: WebRTC, and WebCodecs on the WebSocket.
let hevc = false;
async function canHevc() {
  try {
    if (rtcWanted() && !RTCRtpReceiver.getCapabilities?.('video')?.codecs?.some((c) => /h265/i.test(c.mimeType))) return false;
    const r = await VideoDecoder.isConfigSupported({ codec: 'hvc1.1.6.L153.B0', codedWidth: 1920, codedHeight: 1080 });
    return !!r.supported;
  } catch { return false; }
}

let takeNext = false;      // the next connection takes the Mac from whoever has it
// Watching: the picture of whoever has the Mac, view only, alongside them (watch.go).
let watchNext = new URLSearchParams(location.search).has('watch');   // the next connection only watches (…/mac/?watch: a link to just watch)
let watching = false;      // this one is watching
let closeExtNext = false;  // ...and removes the extended display once it's in
// Second screen: this tab shows only its own extended display, alongside whoever has the
// Mac (vdisplay.go). Kept for the tab's life, so a reload or reconnect stays one.
let secondScreen = sessionStorage.getItem('lane') === 'ext';
let extReady = false;      // this connection's extended display is up (a second screen starts with it)

function connect() {
  if (ws || stopped) return;
  setState('connecting', reconnectText());
  if (unreachable()) retryButton('Try now');
  const url = new URL('stream', location.href);
  if (takeNext) url.searchParams.set('take', '1');
  watching = watchNext;
  if (watching) url.searchParams.set('watch', '1');
  else if (secondScreen) url.searchParams.set('lane', 'ext');
  document.body.classList.toggle('second', secondScreen && !watching);
  markWatching();
  url.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
  ws = new WebSocket(url);
  ws.binaryType = 'arraybuffer';

  ws.onopen = () => {
    retry = 0;
    lostSince = 0;
    extBusy = false;
    extReady = false;
    if (takeNext && closeExtNext) send({ t: 'unextend' });
    takeNext = closeExtNext = false;
    sendStart();
    keepAwake();
    startRTC();   // video starts on the WebSocket and moves to WebRTC once it connects
  };
  ws.onmessage = (e) => (typeof e.data === 'string' ? onEvent(JSON.parse(e.data)) : onBinary(e.data));
  let opened = false;
  ws.addEventListener('open', () => { opened = true; });
  ws.onclose = async (e) => {
    dlog('websocket closed', e.code, e.reason || '');
    ws = null;
    stopRTC(false, true);
    resetDecoder();
    if (stopped) return;
    if (e.code === 4001) return stoppedOnMac(e.reason);
    if (e.code === 4002) return inUse(e.reason);
    if (e.code === 4003) return takenOver(e.reason);
    if (e.code === 4004) return watchEnded(e.reason);
    if (!opened && retry >= 1) {
      // Refused before it opened: find out why instead of retrying blindly.
      const r = await fetch('stream', { cache: 'no-store' }).catch(() => null);
      if (r?.status === 401) return location.replace('/login?next=' + encodeURIComponent(location.pathname));
      if (r?.status === 423) return stoppedOnMac(await r.text().catch(() => ''));
    }
    if (document.visibilityState === 'visible') {
      lostSince ||= performance.now();
      setState('connecting', reconnectText());
      clearTimeout(retryTimer);
      retryTimer = setTimeout(connect, Math.min(5000, 300 * 2 ** retry++));
    }
  };
}

function sendStart() {
  // A second screen shows its own display only: make sure it's up (the same one if it
  // still is: a reconnect finds its windows where they were), then start on it.
  if (secondScreen && !watching && !extReady) { if (!extBusy) sendExtend(); return; }
  const p = PRESETS[settings.quality] || PRESETS.auto;
  const side = Math.min(p.maxSide, Math.round(Math.max(screen.width, screen.height) * devicePixelRatio));
  // rtcFirst: no WebSocket video while WebRTC connects. Over a relay (just after a
  // network switch) it would run seconds behind; the last frame waits instead.
  // cw x ch: this screen, for a Mac with no display of its own, which makes one this size.
  send({ t: 'start', w: side, h: side, cw: screen.width, ch: screen.height, fps: extShown() ? settings.extHz : +settings.fps, maxbr: p.maxbr, localCursor: true, display: settings.display, rtcFirst: rtcWanted(), codec: hevc ? 'hevc' : 'h264', audio: settings.audio && rtcWanted(), ltr: ltrWanted(), layers: ltrWanted() && new URLSearchParams(location.search).has('layers'), tiles: tilesWanted() });
}

// Another device has the Mac. Ask, instead of kicking it (which makes the two fight).
let busyInfo = { extended: false };
function inUse(by) {
  stopped = true;   // no automatic retries while the question is open
  hasFrame = false;
  setState('off', '');
  $('#busyBy').textContent = by || 'another device';
  $('#busyExt').classList.toggle('hidden', !busyInfo.extended);
  $('#busySecond').classList.toggle('hidden', !busyInfo.second);
  $('#busy').classList.remove('hidden');
}

function watchInstead() {
  $('#busy').classList.add('hidden');
  watchNext = true;
  stopped = false;
  retry = 0;
  connect();
}

function markWatching(by) {
  document.body.classList.toggle('view-only', watching || !!caps.viewOnly);
  $('#viewOnlyPill').textContent = watching ? (by ? `Watching · ${by} has control` : 'Watching') : 'View only';
}

// Whoever had the Mac left (or there was nobody): offer to connect normally.
function watchEnded(reason) {
  stopped = true;
  hasFrame = false;
  watching = watchNext = false;
  markWatching();
  setState('off', reason ? reason[0].toUpperCase() + reason.slice(1) + '.' : 'Nothing to watch.');
  retryButton('Connect');
}

// Be a second screen instead: a display of this device's own, next to whoever has the Mac.
function useAsSecondScreen() {
  $('#busy').classList.add('hidden');
  sessionStorage.setItem('lane', 'ext');
  secondScreen = true;
  stopped = false;
  retry = 0;
  connect();
  document.documentElement.requestFullscreen?.().catch(() => {});   // needs this tap
}

function secondScreenEnded(note) {
  sessionStorage.removeItem('lane');
  secondScreen = false;
  stopped = true;
  hasFrame = false;
  ws?.close(1000, 'Second screen closed');
  stopRTC(false);
  setState('off', note || 'The second screen was closed.');
  splashAction('Connect again', '');
  const a = $('#splashAction');
  a.onclick = (e) => { e.preventDefault(); a.classList.add('hidden'); a.onclick = null; stopped = false; retry = 0; connect(); };
}

function leaveBusy(take, closeExt) {
  $('#busy').classList.add('hidden');
  if (!take) { setState('off', 'Not connected: the Mac is in use.'); splashAction('Try again', ''); const a = $('#splashAction'); a.onclick = (e) => { e.preventDefault(); a.classList.add('hidden'); a.onclick = null; stopped = false; retry = 0; connect(); }; return; }
  takeNext = true;
  closeExtNext = closeExt;
  stopped = false;
  retry = 0;
  connect();
}

// Another device took over this one's stream: say so, and stay put until asked.
function takenOver(by) {
  stopped = true;
  hasFrame = false;
  setState('off', `${by || 'Another device'} took over this Mac.`);
  const a = $('#splashAction');
  splashAction('Take it back', '');
  a.onclick = (e) => {
    e.preventDefault();
    a.classList.add('hidden');
    a.onclick = null;
    takeNext = true;
    stopped = false;
    retry = 0;
    connect();
  };
}

function stoppedOnMac(reason) {
  stopped = true;
  hasFrame = false;
  // Paused from the Mac's menu bar: refused until someone at the Mac resumes it.
  setState('off', /paused/.test(reason || '') ? 'Sharing is paused on the Mac.' : 'Screen sharing was stopped on the Mac.');
  const a = $('#splashAction');
  splashAction('Try again', '');
  a.onclick = (e) => {
    e.preventDefault();
    a.classList.add('hidden');
    a.onclick = null;
    stopped = false;
    retry = 0;
    connect();
  };
}

// Input goes over WebRTC once it's up: UDP, so one lost packet never holds up the rest.
// Pointer positions take the channel that never resends (the next one supersedes it);
// everything that must arrive, in order, takes the reliable one. Big or control
// messages (start, clipboard, WebRTC setup) stay on the WebSocket.
const OVER_RTC = new Set(['rel', 'btn', 'click', 'scroll', 'key', 'text', 'media', 'ping', 'lost', 'ltr', 'tiles']);
// A view-only guest sends only what keeps the stream going (the Mac enforces the same).
const VIEW_ONLY_SENDS = new Set(['start', 'kf', 'resend', 'ping', 'spong', 'bye', 'vstats', 'dlog', 'rtc-offer', 'rtc-off', 'fack', 'lack', 'lost', 'ltr']);
function send(obj) {
  if ((caps.viewOnly || watching) && !VIEW_ONLY_SENDS.has(obj.t)) return;
  if (watching && (obj.t === 'start' || obj.t.startsWith('rtc'))) return;   // the picture is someone else's stream
  const dc = obj.t === 'abs' || obj.t === 'lack' ? moveDC : OVER_RTC.has(obj.t) ? inputDC : null;
  // While WebRTC is reconnecting (pc 'disconnected'), the WebSocket may still get through.
  if (dc?.readyState === 'open' && pc?.connectionState === 'connected') { dc.send(JSON.stringify(obj)); return; }
  if (ws && ws.readyState === 1) ws.send(JSON.stringify(obj));
}

// Debug logging: only when the Mac runs a debug build (`make DEBUG=1`), which says so as the
// stream opens. Lines go to the console and into the Mac's log, so a phone can be debugged
// without Safari's inspector. Otherwise dlog returns at once.
let debugOn = false;
function dlog(...parts) {
  if (!debugOn) return;
  const s = parts.map((p) => (typeof p === 'string' ? p : JSON.stringify(p))).join(' ');
  console.debug('[tailreach]', s);
  send({ t: 'dlog', s: s.slice(0, 300) });
}

// Drop the connection while the app is in the background; resume instantly on return.
// Leaving says so at once (iOS may freeze the page before a WebSocket close gets out),
// so the Mac's "Screen shared" panel goes away immediately rather than after a timeout.
function leave() {
  releaseKeys();
  mods();   // a modifier tapped on the toolbar doesn't carry over to whatever comes next
  send({ t: 'bye' });
  stopRTC(false);
  ws?.close();
}
document.addEventListener('visibilitychange', () => {
  dlog('page', document.visibilityState);
  if (document.visibilityState === 'hidden') leave();
  else connect();
});
window.addEventListener('pagehide', leave);
// ⌘W, ⌘Q and ⌘R meant for the Mac would close or reload this tab: outside full screen the
// browser keeps those keys. So while ⌘ or Ctrl is held on a computer, leaving asks first.
// (Our own navigations never happen with a key held, so they aren't asked about.)
let cmdHeld = false;
const trackCmd = (e) => { cmdHeld = e.metaKey || e.ctrlKey; };
document.addEventListener('keydown', trackCmd, true);
document.addEventListener('keyup', trackCmd, true);
window.addEventListener('blur', () => { cmdHeld = false; });
window.addEventListener('beforeunload', (e) => {
  if (cmdHeld && ws && !watching) { e.preventDefault(); e.returnValue = ''; }
});

async function keepAwake() {
  try { wakeLock = await navigator.wakeLock?.request('screen'); } catch {}
}

// ---------- video ----------
function resetDecoder() {
  try { decoder?.close(); } catch {}
  decoder = null;
  waitKey = true;
}

// Video bytes received on the WebSocket, acknowledged after each frame: the Mac keeps only
// about a round trip's worth unacknowledged, so this path never runs seconds behind.
let wsVideoBytes = 0;

function onBinary(buf) {
  const type = new Uint8Array(buf, 0, 1)[0];
  if (type === 2) { wsVideoBytes += buf.byteLength; send({ t: 'fack', b: wsVideoBytes }); }
  if (type === 1) {                     // decoder config: [u16 len][json][avcC]
    const dv = new DataView(buf);
    const jlen = dv.getUint16(1);
    const cfg = JSON.parse(new TextDecoder().decode(new Uint8Array(buf, 3, jlen)));
    const description = new Uint8Array(buf.slice(3 + jlen));
    resetDecoder();
    decoder = new VideoDecoder({
      output: drawFrame,
      error: (err) => { console.warn('decoder', err); resetDecoder(); send({ t: 'resend' }); },
    });
    // 'prefer-hardware' means hardware only in Chrome: a device without a hardware decoder
    // for this (an old laptop, Linux without VA-API) would get no picture at all.
    const dcfg = { codec: cfg.codec, codedWidth: cfg.w, codedHeight: cfg.h, description, optimizeForLatency: true };
    const dec = decoder;
    VideoDecoder.isConfigSupported({ ...dcfg, hardwareAcceleration: 'prefer-hardware' })
      .then((r) => r.supported, () => false)
      .then((hw) => {
        if (decoder !== dec || dec.state === 'closed') return;
        dec.configure({ ...dcfg, hardwareAcceleration: hw ? 'prefer-hardware' : 'no-preference' });
        send({ t: 'kf' });   // the keyframe that came with the config may have gone by meanwhile
      });
    if (canvas.width !== cfg.w || canvas.height !== cfg.h) {
      canvas.width = cfg.w;
      canvas.height = cfg.h;
      layout();
    }
    return;
  }
  if (type === 2 && decoder && decoder.state === 'configured') {   // [u8 key][u64 µs][AVCC]
    const dv = new DataView(buf);
    const key = dv.getUint8(1) === 1;
    if (waitKey && !key) return;
    // A device that can't keep up skips ahead instead of falling behind.
    if (decoder.decodeQueueSize > 4 && !key) { waitKey = true; send({ t: 'kf' }); return; }
    waitKey = false;
    decoder.decode(new EncodedVideoChunk({
      type: key ? 'key' : 'delta',
      timestamp: Number(dv.getBigUint64(2)),
      data: new Uint8Array(buf, 10),
    }));
  }
}

// Frames are shown in step with the display's refresh: if two arrive within one
// refresh, only the newest is drawn. Keeps motion even and never queues up lag.
let pendingFrame = null;
let drawScheduled = false;

function drawFrame(frame) {
  pendingFrame?.close();
  pendingFrame = frame;
  if (!drawScheduled) {
    drawScheduled = true;
    requestAnimationFrame(paint);
  }
}

function paint() {
  drawScheduled = false;
  const frame = pendingFrame;
  pendingFrame = null;
  if (!frame) return;
  if (stopped) { frame.close(); return; }   // decoded just as the session ended: don't say "Connected" again
  ctx2d.drawImage(frame, 0, 0, canvas.width, canvas.height);
  frame.close();
  for (const t of tiles.values()) ctx2d.drawImage(t.bmp, t.x, t.y);   // still tiles stay on top (direct video)
  stats.frames++;
  hasFrame = true;
  if (document.body.dataset.state !== 'on' || document.body.classList.contains('stale')) { setState('on', 'Connected'); drawCursor(); }
}

// ---------- WebRTC video ----------
// Same H.264, carried like AirPlay/FaceTime: UDP over the tailnet, a minimal jitter
// buffer, congestion control. Safari's hardware decoder plays it in a <video>. If it
// can't connect, video simply stays on the WebSocket.
const video = $('#video');
let pc = null;
let rtcTimer = 0;
let rtcStall = 0;
let rtcRetry = 0;
let rtcRetries = 0;
let inputDC = null;   // ordered, reliable
let moveDC = null;    // unordered, never resent

function rtcWanted() { return !!window.RTCPeerConnection && store.get('transport', 'auto') !== 'ws'; }

async function startRTC(keepPicture = false) {
  if (!rtcWanted() || watching) return;   // a watcher's picture comes over the WebSocket
  stopRTC(false, keepPicture);
  try {
    // tailnet only: no STUN/TURN. Direct video in Chrome needs the encoded-streams switch.
    pc = new RTCPeerConnection({ iceServers: [], ...(directHow() === 'streams' && { encodedInsertableStreams: true }) });
    if (directHow() === 'transform') await directWorkerReady();
    const tr = pc.addTransceiver('video', { direction: 'recvonly' });
    if (settings.audio) pc.addTransceiver('audio', { direction: 'recvonly' });
    inputDC = pc.createDataChannel('input');
    moveDC = pc.createDataChannel('move', { ordered: false, maxRetransmits: 0 });
    for (const dc of [inputDC, moveDC]) dc.onmessage = (e) => onEvent(JSON.parse(e.data));   // pongs, cursor reports
    tilesStart(pc);
    try {
      const want = hevc ? /h265/i : /h264/i;
      const codecs = RTCRtpReceiver.getCapabilities('video').codecs.filter((c) => want.test(c.mimeType));
      if (codecs.length) tr.setCodecPreferences(codecs);
    } catch {}
    pc.ontrack = (e) => {
      if (e.track.kind === 'audio') { sound.srcObject = new MediaStream([e.track]); playSound(); return; }
      startDirect(e.receiver);
      try { e.receiver.jitterBufferTarget = 0; } catch {}   // show frames as soon as they're decodable
      try { e.receiver.playoutDelayHint = 0; } catch {}
      video.srcObject = new MediaStream([e.track]);
      video.play().catch(() => {});
      // One callback chain per track: a chain from an earlier connection would count every frame again.
      const gen = ++frameGen;
      if (video.requestVideoFrameCallback) video.requestVideoFrameCallback((n, m) => onVideoFrame(n, m, false, gen));
      else watchVideo();   // Firefox: no per-frame callback, so poll playback instead
    };
    pc.onconnectionstatechange = () => {
      if (!pc) return;
      dlog('webrtc', pc.connectionState);
      clearTimeout(rtcStall);
      if (['failed', 'closed'].includes(pc.connectionState)) reofferRTC();
      // 'disconnected' often recovers by itself (a 5G dip); if it doesn't, connect afresh.
      else if (pc.connectionState === 'disconnected') rtcStall = setTimeout(reofferRTC, 1500);
    };
    await pc.setLocalDescription(await pc.createOffer());
    await gathered(pc, 1000);
    send({ t: 'rtc-offer', sdp: pc.localDescription.sdp });
    rtcTimer = setTimeout(() => { if (!rtcLive) fallbackToWS(); }, 5000);
  } catch {
    fallbackToWS();
  }
}

function gathered(conn, ms) {
  return new Promise((resolve) => {
    if (conn.iceGatheringState === 'complete') return resolve();
    const t = setTimeout(resolve, ms);
    conn.addEventListener('icegatheringstatechange', () => {
      if (conn.iceGatheringState === 'complete') { clearTimeout(t); resolve(); }
    });
  });
}

// A dropped WebRTC connection (network switch, long dip): offer a fresh one at once,
// holding the last frame. The WebSocket picture is the last resort, after two tries.
let rtcReoffers = 0;
let rtcLive = false;   // frames are arriving over the current connection
function reofferRTC() {
  if (!ws || ws.readyState !== 1) return;   // the WebSocket reconnect starts WebRTC itself
  if (!directOn) directGiveUp('no frame before WebRTC dropped');   // never leave a stalled transform in the way
  if (rtcReoffers++ >= 2) return fallbackToWS();
  dlog('webrtc re-offer, try', rtcReoffers);
  setState('connecting', 'Reconnecting');
  startRTC(true);
}

function fallbackToWS() {
  if (!pc) return;
  directGiveUp('WebRTC fell back');
  dlog('webrtc gave up: video on the WebSocket; next try in', 5 * 2 ** rtcRetries, 's');
  stopRTC(true);
  // Video carries on over the WebSocket; try WebRTC again a little later (backing off).
  clearTimeout(rtcRetry);
  if (rtcRetries < 4) rtcRetry = setTimeout(() => { if (ws?.readyState === 1) startRTC(); }, 5000 * 2 ** rtcRetries++);
}

function stopRTC(tellServer, keepPicture = false) {
  stopDirect();
  clearTimeout(rtcTimer);
  clearTimeout(rtcStall);
  inputDC = moveDC = null;
  rtcLive = false;
  if (pc) {
    pc.close();
    pc = null;
    if (tellServer) send({ t: 'rtc-off' });   // the Mac switches video to the WebSocket
  }
  if (keepPicture && document.body.classList.contains('rtc')) return;   // last frame stays up, dimmed
  video.srcObject = null;
  document.body.classList.remove('rtc');
}

// ---------- direct video ----------
// Parsec-style: show each frame the moment it's decoded. WebRTC hands every complete frame
// to us (encoded streams in Chrome and Edge, RTCRtpScriptTransform in Safari and Firefox)
// before its jitter buffer; WebCodecs decodes it on the GPU and it's drawn on the
// low-latency canvas, the same renderer the WebSocket path uses. The <video> keeps playing,
// hidden: its decoder notices lost frames and asks the Mac for a keyframe, which reaches
// ours too.
let directDec = null, directWorker = null, directOn = false, directKey = true, directAsked = 0;
let directBehind = 0;     // when the decoder's queue last got long, or 0
function askKeyframe() {
  const now = performance.now();
  if (now - directAsked < 1000) return;
  directAsked = now;
  send({ t: 'kf' });
}
let directCfg = null;    // the decoder setup this browser takes, or null: no direct video
let directFed = 0, directLastOut = 0;   // frames given to the decoder since it last gave one back, and when that was
let directErrors = [];   // recent decoder failures; too many and this session goes back to <video>
// Whether every frame also goes on to the hidden <video>. With LTR, once direct video has run
// well for a moment, only keyframes do: the phone decodes the stream once, not twice.
let directNative = true, directOnlyTimer = 0;
function setDirectNative(on) {
  clearTimeout(directOnlyTimer);
  if (directNative === on) return;
  directNative = on;
  directWorker?.postMessage({ native: on });
  dlog('frames to the <video> too:', on);
}

// No description: WebRTC frames are Annex B, with the parameter sets in each keyframe.
async function directConfig() {
  if (!settings.direct || !window.VideoDecoder) return null;
  for (const hardwareAcceleration of ['prefer-hardware', 'no-preference']) {
    const cfg = { codec: hevc ? 'hvc1.1.6.L153.B0' : 'avc1.640034', optimizeForLatency: true, hardwareAcceleration };
    try { if ((await VideoDecoder.isConfigSupported(cfg)).supported) return cfg; } catch {}
  }
  return null;
}

function directHow() {
  if (!directCfg) return '';
  // Chrome has both, but passes no frames through a script transform on a receiver here.
  if (window.RTCRtpReceiver?.prototype.createEncodedStreams) return 'streams';
  if (window.RTCRtpScriptTransform) return 'transform';
  return '';
}

function startDirect(receiver) {
  const how = directHow();
  if (!how || receiver.track.kind !== 'video') return;
  try {
    if (how === 'transform') {
      if (!directWorker) return;
      receiver.transform = new RTCRtpScriptTransform(directWorker, {});
    } else {
      const { readable, writable } = receiver.createEncodedStreams();
      readable.pipeThrough(new TransformStream({
        transform(frame, out) {
          const key = frame.type === 'key';
          directFeed({ data: frame.data.slice(0), key, ts: frame.timestamp });
          if (directNative || key) out.enqueue(frame);
        },
      })).pipeTo(writable).catch(() => {});
    }
    dlog('direct video:', how);
  } catch (err) { dlog('direct video unavailable', String(err)); stopDirect(); }
}

// The worker must be running before the transform is attached, and the transform attached
// as the connection is set up: Chrome passes no frames through one attached later.
function directWorkerReady() {
  return new Promise((resolve) => {
    const w = directWorker = new Worker('rtcworker.js');
    const t = setTimeout(resolve, 1000);
    w.onmessage = (e) => {
      if (e.data.ready) { clearTimeout(t); resolve(); } else if (w === directWorker) directFeed(e.data);
    };
  });
}

// Firefox's decoders (Media Foundation on Windows) can keep showing the old picture when the
// size changes mid-stream, e.g. on switching to an extended display. A keyframe is decodable
// on its own, so there a fresh decoder takes each one: keyframes are rare (start, a new size,
// recovery), and every other browser keeps its decoder.
const freshDecoderPerKey = /Firefox\//.test(navigator.userAgent);

// ---- losses, on the direct path ----
// Each frame carries a tag from the Mac (frametag.go): its number, how many reference frames
// have been sent, and flags. A gap that included a reference frame breaks every frame after it
// until a repair: a keyframe, or with LTR a small P-frame that refers only to a frame this
// decoder acknowledged having. Frames can reach us out of order while a resend is on its
// way, so a gap waits a moment for the missing frame before it counts as a loss.
const TAG_ACK = 1, TAG_REFRESH = 2, TAG_NOREF = 4;
const TAG_UUID = 'tailreach-frame1';
// How long to wait for a missing frame: its resend needs a round trip to arrive, so on a
// far-away Mac (a Mac mini a country away) 100 ms would give up on every repair that was
// already coming. Bounded: past that, asking for a repair is quicker than waiting.
let rttBase = 0;
function gapWait() { return Math.min(400, Math.max(100, rttBase * 1.2 + 20)); }
let tagLast = null;     // { n, r } of the last frame fed to the decoder
let tagHeld = [];       // frames after a gap, waiting for it to fill
let tagGapTimer = 0;
let tagLost = false, tagLostAsked = -Infinity;
const tagAcks = new Map();   // decoder timestamp → RTP timestamp, for frames to acknowledge once decoded

// LTR loss recovery: opt-in for now (?ltr=1), and only where we decode frames ourselves.
// With it, ?layers=1 adds temporal layers: lost packets of frames nothing refers to aren't resent.
function ltrWanted() { return !!directCfg && !!directHow() && new URLSearchParams(location.search).has('ltr'); }

// readTag finds our SEI message among the NAL units before the first slice.
function readTag(buf) {
  const b = new Uint8Array(buf);
  let note = null;
  for (let i = 0; i + 4 < b.length;) {
    // next start code (3 or 4 bytes)
    if (!(b[i] === 0 && b[i + 1] === 0 && (b[i + 2] === 1 || (b[i + 2] === 0 && b[i + 3] === 1)))) { i++; continue; }
    const at = i + (b[i + 2] === 1 ? 3 : 4);
    const h264 = b[at] & 0x1f, h265 = (b[at] >> 1) & 0x3f;
    const isSei = hevc ? h265 === 39 : h264 === 6;
    if (!isSei) {
      if (hevc ? h265 < 32 : h264 >= 1 && h264 <= 5) return null;   // a slice: no tag before it
      i = at; continue;
    }
    const rbsp = [];
    for (let j = at + (hevc ? 2 : 1), z = 0; j < b.length && (rbsp.length < 2 || rbsp.length < rbsp[1] + 2); j++) {
      if (z >= 2 && b[j] === 3) { z = 0; continue; }
      rbsp.push(b[j]);
      z = b[j] === 0 ? z + 1 : 0;
    }
    const u32 = (k) => ((rbsp[k] << 24) | (rbsp[k + 1] << 16) | (rbsp[k + 2] << 8) | rbsp[k + 3]) >>> 0;
    const uuid = rbsp[0] === 5 && rbsp.length >= 18 ? String.fromCharCode(...rbsp.slice(2, 18)) : '';
    if (uuid === TAG_UUID && rbsp[1] === 25) {
      return { n: u32(18), r: u32(22), flags: rbsp[26], tiles: note };
    }
    if (uuid === TILES_UUID && rbsp[1] >= 22) {   // still tiles: the cells this frame changed (comes first)
      const cols = rbsp[22], rows = rbsp[23];
      if (rbsp[1] === 16 + 6 + ((cols * rows + 7) >> 3)) note = { seq: u32(18), cols, rows, bits: rbsp.slice(24, rbsp[1] + 2) };
    }
    i = at;
  }
  return null;
}

function tagReset() {
  tagLast = null; tagHeld = []; tagLost = false;
  clearTimeout(tagGapTimer); tagGapTimer = 0;
}

// Can f be decoded right after the last frame fed? Yes if nothing is missing in between, or
// only frames nothing refers to, or it doesn't depend on what's missing (keyframe, repair).
function tagFits(f) {
  if (f.key || f.tag.flags & TAG_REFRESH || !tagLast) return true;
  const refsBefore = f.tag.r - (f.tag.flags & TAG_NOREF ? 0 : 1);
  return f.tag.n === tagLast.n + 1 || refsBefore === tagLast.r;
}

function directFeed(f) {
  if (!directCfg) return;
  f.tag = readTag(f.data);
  if (!f.tag) return directDecode(f);   // an older Mac: no tags, no loss handling
  tilesSeen(f.tag);   // before anything is decoded or dropped: every frame's changes count
  if (f.key) tagReset();
  if (tagLost) {
    if (!(f.tag.flags & TAG_REFRESH)) return askRepair();   // nothing decodable until the repair arrives
    tagLost = false;
    dlog('loss repaired by', f.key ? 'a keyframe' : 'an LTR refresh');
  }
  if (tagLast && f.tag.n <= tagLast.n) return;   // a late copy of one already passed
  tagHeld.push(f);
  tagHeld.sort((a, b) => a.tag.n - b.tag.n);
  while (tagHeld.length && tagFits(tagHeld[0])) tagFeed(tagHeld.shift());
  if (!tagHeld.length) { clearTimeout(tagGapTimer); tagGapTimer = 0; return; }
  if (!tagGapTimer) tagGapTimer = setTimeout(tagGapExpired, gapWait());
}

// The missing frame didn't come: a loss. Whatever is held after it can't be decoded.
function tagGapExpired() {
  tagGapTimer = 0;
  if (!tagHeld.length) return;
  dlog('frame lost after', tagLast?.n, '; held', tagHeld.length);
  tagHeld = [];
  tagLost = true;
  tagLostAsked = -Infinity;   // ask at once
  askRepair();
}

function askRepair() {
  const now = performance.now();
  if (now - tagLostAsked < 300) return;   // the repair is on its way (or this ask was lost: ask again)
  tagLostAsked = now;
  send({ t: 'lost' });
}

// ---- still tiles (opt-in for now, ?tiles=1, direct video only) ----
// Once part of the Mac's screen has stopped changing, the Mac sends it again as a lossless
// PNG of its pixels (tiles.go), drawn over the video: text exactly as on the Mac, in full
// colour, whatever the codec made of it. The frame is a grid of cells, and every frame says
// which cells changed since the one before. A tile goes the moment a frame with a newer
// change to its cell arrives, before that frame is shown, so a tile can never sit over
// content that has moved on. A frame we never saw could have changed anything: then all
// tiles go, and the Mac sends them again.
const TILES_UUID = 'tailreach-tiles1';
let tilesDC = null;
const tiles = new Map();   // cell → { seq, x, y, bmp }
let tileChanged = [];      // cell → capture number of its latest change we know of
let tileFloor = 0;         // tiles from captures before this may be stale (after a lost frame)
let tileGrid = '';         // cols x rows of the notes
let tileLastN = null;      // frame number of the last tagged frame seen
let tileLostAt = false;    // a frame went missing: the next note sets the floor
let tileResetAsked = -Infinity;
function tilesWanted() { return !!directCfg && !!directHow() && new URLSearchParams(location.search).has('tiles'); }

function tilesClear() {
  for (const t of tiles.values()) t.bmp.close();
  tiles.clear();
}

// A new connection: frame numbers start again, and tiles come on a new channel.
function tilesStart(pc) {
  tilesClear();
  tileChanged = []; tileFloor = 0; tileGrid = ''; tileLastN = null; tileLostAt = false;
  tilesDC = null;
  if (!tilesWanted()) return;
  tilesDC = pc.createDataChannel('tiles');   // reliable, ordered; the Mac paces what it sends
  tilesDC.binaryType = 'arraybuffer';
  tilesDC.onmessage = (e) => onTile(e.data);
}

function tilesStop() {
  if (!tilesDC) return;
  send({ t: 'tiles', on: false });
  try { tilesDC.close(); } catch {}
  tilesDC = null;
  tilesClear();
}

// Every tagged frame, as it arrives: drop tiles its changes reach.
function tilesSeen(tag) {
  if (!tilesDC) return;
  if (tileLastN !== null && tag.n > tileLastN + 1) tilesLost();   // frames in between not seen (yet)
  if (tileLastN === null || tag.n > tileLastN) tileLastN = tag.n;
  const t = tag.tiles;
  if (!t) return;
  const grid = `${t.cols}x${t.rows}`;
  if (grid !== tileGrid) { tilesClear(); tileChanged = []; tileGrid = grid; }
  if (tileLostAt) { tileLostAt = false; tileFloor = Math.max(tileFloor, t.seq); }
  for (let i = 0; i < t.cols * t.rows; i++) {
    if (!(t.bits[i >> 3] & (0x80 >> (i & 7)))) continue;
    if (!(tileChanged[i] >= t.seq)) tileChanged[i] = t.seq;
    const tile = tiles.get(i);
    if (tile && tile.seq < t.seq) { tile.bmp.close(); tiles.delete(i); }
  }
}

// A frame we may never see: what it changed is unknown, so no tile can be trusted.
function tilesLost() {
  tilesClear();
  tileLostAt = true;
  const now = performance.now();
  if (now - tileResetAsked < 1000) return;
  tileResetAsked = now;
  send({ t: 'tiles', reset: true });   // send them all again
}

// A tile from the Mac: [u32 capture number][u16 cell][u16 x, y, w, h][u16 frame w, h][PNG]
async function onTile(buf) {
  if (!(buf instanceof ArrayBuffer) || buf.byteLength < 18) return;
  const d = new DataView(buf);
  const seq = d.getUint32(0), cell = d.getUint16(4), x = d.getUint16(6), y = d.getUint16(8);
  const fw = d.getUint16(14), fh = d.getUint16(16);
  const fresh = () => !!tilesDC && fw === canvas.width && fh === canvas.height
    && seq >= tileFloor && !tileLostAt && seq >= (tileChanged[cell] ?? 0);
  if (!fresh()) return;
  let bmp;
  try { bmp = await createImageBitmap(new Blob([new Uint8Array(buf, 18)], { type: 'image/png' })); } catch { return; }
  if (!fresh()) { bmp.close(); return; }   // its cell changed while it was being decoded
  tiles.get(cell)?.bmp.close();
  tiles.set(cell, { seq, x, y, bmp });
  if (hasFrame && directOn) ctx2d.drawImage(bmp, x, y);   // a still screen sends no frames: draw it now
}

function tagFeed(f) {
  tagLast = { n: f.tag.n, r: f.tag.r };
  if (f.tag.flags & TAG_ACK) {
    tagAcks.set(Math.round(f.ts / 0.09), f.ts);
    if (tagAcks.size > 120) tagAcks.delete(tagAcks.keys().next().value);
  }
  directDecode(f);
}

function directDecode({ data, key, ts }) {
  if (key && directDec && freshDecoderPerKey) {
    try { directDec.close(); } catch {}
    directDec = null;
  }
  if (!directDec) {
    // Joined mid-stream (the transform starts a moment after the video): ask for a keyframe.
    if (!key) return askKeyframe();
    directDec = new VideoDecoder({ output: directFrame, error: directFailed });
    directDec.configure(directCfg);
    directFed = 0; directLastOut = performance.now();
  }
  // Waiting for a keyframe: keep asking. The Mac turns down a request that comes just after a
  // keyframe it sent, so asking only once could leave the picture still until its next one.
  if (directKey && !key) return askKeyframe();
  // A device that can't keep up skips ahead instead of falling behind. A big keyframe takes
  // a phone a moment to decode and frames queue behind it: only a backlog that lasts counts.
  if (directDec.decodeQueueSize > 3 && !key) {
    const now = performance.now();
    directBehind ||= now;
    if (now - directBehind > 300) {
      dlog('decoder behind by', directDec.decodeQueueSize, 'frames: skipping to a keyframe');
      directBehind = 0; directKey = true; tagReset();
      return askKeyframe();
    }
  } else directBehind = 0;
  directKey = false;
  directDec.decode(new EncodedVideoChunk({ type: key ? 'key' : 'delta', timestamp: Math.round(ts / 0.09), data }));
  directFed++;
}

// Some decoders stop giving frames back without any error: the picture would freeze while
// input carries on. Frames waiting 1.5 s with nothing back: start a fresh decoder (3 times in
// 10 s and this session goes back to the <video>). A still screen sends nothing, so never trips it.
setInterval(() => {
  if (directDec && directFed > 0 && performance.now() - directLastOut > 1500) directFailed(new Error('decoder stalled'));
}, 500);

function directFrame(frame) {
  directFed = 0;
  directLastOut = performance.now();
  const rtpTs = tagAcks.get(frame.timestamp);
  if (rtpTs !== undefined) { tagAcks.delete(frame.timestamp); send({ t: 'lack', ts: rtpTs }); }
  if (canvas.width !== frame.displayWidth || canvas.height !== frame.displayHeight) {
    canvas.width = frame.displayWidth;
    canvas.height = frame.displayHeight;
    tilesClear();   // tiles of the old size
    layout();
  }
  if (!directOn) {
    directOn = true; document.body.classList.add('direct'); markDirect();
    if (ltrWanted()) {
      send({ t: 'ltr', on: true });   // the Mac may now ignore the <video>'s keyframe requests
      directOnlyTimer = setTimeout(() => { if (directOn) setDirectNative(false); }, 2000);
    }
  }
  // Drawn the moment it's decoded, not at the next animation frame: the canvas is
  // desynchronized, so it reaches the screen without waiting for the page's own refresh.
  pendingFrame?.close();
  pendingFrame = frame;
  paint();
}

function directFailed(err) {
  dlog('direct decoder', String(err));
  try { directDec?.close(); } catch {}
  directDec = null;
  directFed = 0;
  directKey = true;
  tagReset();
  const now = performance.now();
  directErrors = directErrors.filter((t) => now - t < 10000).concat(now);
  if (directErrors.length >= 3) return directGiveUp('decoder keeps failing');   // the <video> carries on by itself
  send({ t: 'kf' });
}

// Direct video off for the rest of this page's life: the plain <video> path is always there.
// Frames still pass through a running worker to the <video>; the next connection has none.
function directGiveUp(why) {
  if (!directCfg) return;
  dlog('direct video off for this session:', why);
  directCfg = null;
  directOn = false;
  document.body.classList.remove('direct');
  markDirect();
  setDirectNative(true);
  send({ t: 'ltr', on: false });   // the <video> recovers by itself again: keyframe requests count
  tilesStop();   // nothing to draw them on
}

function markDirect() {
  const el = $('#directState');
  if (el) el.textContent = !settings.direct ? 'Off' : directOn ? 'Active: frames are shown as soon as they’re decoded'
    : directCfg ? 'Waiting for video' : 'Not available in this browser';
}

function stopDirect() {
  try { directDec?.close(); } catch {}
  directWorker?.terminate();
  directDec = directWorker = null;
  directKey = true;
  directOn = false;
  directNative = true;   // a new worker starts passing everything on
  clearTimeout(directOnlyTimer);
  tagReset();
  document.body.classList.remove('direct');
}

// The Mac's sound, when switched on. Browsers only start sound from a tap, so the switch's
// own tap starts it, and any later tap restarts it if the browser paused it.
const sound = new Audio();
sound.autoplay = true;
sound.setAttribute('playsinline', '');
function playSound() { if (settings.audio && sound.srcObject) sound.play().catch(() => {}); }
document.addEventListener('pointerdown', () => { if (sound.paused) playSound(); }, true);

// Browsers without requestVideoFrameCallback: detect the first frame and count frames by polling.
function watchVideo() {
  let seen = 0;
  const tick = () => {
    if (!video.srcObject) return;
    const q = video.getVideoPlaybackQuality?.();
    const total = q ? q.totalVideoFrames : (video.readyState >= 2 ? seen + 1 : seen);
    if (total > seen && video.videoWidth) {
      stats.frames += total - seen;
      seen = total;
      onVideoFrame(0, { width: video.videoWidth, height: video.videoHeight }, true);
    }
    setTimeout(tick, 100);
  };
  tick();
}

let frameGen = 0;

function onVideoFrame(now, meta, polled, gen) {
  if (!video.srcObject || (!polled && gen !== frameGen)) return;
  if (!polled && !directOn) stats.frames++;   // direct video counts its own, as it draws them
  if (canvas.width !== meta.width || canvas.height !== meta.height) {
    canvas.width = meta.width;   // canvas carries the stream size for layout, cursor and input maths
    canvas.height = meta.height;
    layout();
  }
  if (!rtcLive) {
    rtcLive = true;
    document.body.classList.add('rtc');
    clearTimeout(rtcTimer);
    rtcRetries = 0;
    rtcReoffers = 0;
  }
  hasFrame = true;
  if (document.body.dataset.state !== 'on' || document.body.classList.contains('stale')) { setState('on', 'Connected'); drawCursor(); }
  if (!polled) video.requestVideoFrameCallback((n, m) => onVideoFrame(n, m, false, gen));
}

function onEvent(ev) {
  switch (ev.t) {
    case 'debug': debugOn = true; dlog('viewer', navigator.userAgent, `${screen.width}x${screen.height}@${devicePixelRatio}`); break;
    case 'started':
      screenPts.w = ev.ptW; screenPts.h = ev.ptH;
      shownDisplay = ev.display;
      markDisplays();
      drawCursor();
      break;
    case 'displays': displays = ev.list; markDisplays(); if (pendingExt) finishExtend(pendingExt, true); break;
    case 'busy': busyInfo = ev; break;
    case 'extended':
      extBusy = false;
      if (ev.name) { extName = ev.name; store.set('extName', ev.name); }   // which display is this device's
      if (secondScreen && !watching && (ev.error || !ev.id)) { secondScreenEnded(ev.error); break; }
      if (ev.id) extReady = true;
      if (ev.error) { $('#extErr').textContent = ev.error; markExtend(); break; }
      // The Mac announces the new display a moment later: switch to it when it shows up in
      // the list (or after 2 s regardless). 0 means it was removed.
      if (!ev.id) { extGot = null; chooseDisplay(0); if (ev.note) flash(ev.note); break; }
      extGot = ev.w ? { w: ev.w, h: ev.h, retina: !!ev.retina } : null;
      // Same display, new frame rate: restart the stream only, and leave the panel open.
      if (ev.id === shownDisplay) { markExtend(); sendStart(); break; }
      pendingExt = ev.id;
      setTimeout(() => finishExtend(ev.id), 2000);
      finishExtend(ev.id, true);
      break;
    case 'cursor':
      // The Mac's position is the truth, but while you're moving it we trust our prediction.
      macCursor = ev;
      settleCursor();
      break;
    case 'cursorImage': setCursorImage(ev); break;
    case 'stats':
      stats.kbps = ev.kbps;
      stats.path = ev.path || '';
      stats.rec = !!ev.rec;
      stats.scale = ev.scale || 1;   // the Mac captures fewer pixels on a slow link (layout and input don't care)
      document.body.classList.toggle('relayed', !!stats.path && stats.path !== 'direct');
      break;
    case 'pong':
      stats.rtt = Math.round(performance.now() - ev.at);
      // the path's base round trip: drops at once, rises slowly (one slow reply is a queue, not distance)
      rttBase = rttBase ? Math.min(stats.rtt, rttBase + (stats.rtt - rttBase) * 0.1) : stats.rtt;
      break;
    case 'sping':   // the Mac's path probe: answer at once, on the same unordered channel
      if (moveDC?.readyState === 'open') moveDC.send(JSON.stringify({ t: 'spong', at: ev.at }));
      break;
    case 'lock': setLocked(ev.locked); break;
    case 'rtc-answer': pc?.setRemoteDescription({ type: 'answer', sdp: ev.sdp }).catch(() => fallbackToWS()); break;
    case 'rtc-failed': reofferRTC(); break;
    case 'error':
      if (locked) break;   // capture pauses while the Mac is locked; that's expected
      setState('off', ev.needsPermission
        ? 'Allow Screen Recording for tailreach on the Mac (System Settings → Privacy & Security), then try again.'
        : `Mac: ${ev.msg}`);
      // Still connected: asking the Mac to start the capture again is enough.
      retryButton('Try again', () => { setState('connecting', 'Connecting'); sendStart(); });
      break;
    case 'warn':
      // Input blocked on the Mac: say so instead of letting the local cursor pretend.
      $('#toastText').textContent = 'Mac is blocking input. Allow tailreach in Privacy & Security → Accessibility.';
      $('#toast').classList.remove('hidden');
      clearTimeout(onMacClipboard.t);
      break;
    case 'clip': onMacClipboard(ev); break;
    case 'watching': markWatching(ev.by); break;
    case 'expiring': {   // the sign-in's 12 h (or a guest's time) is nearly up
      const at = new Date(ev.at).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });
      $('#toastText').textContent = `Your sign-in ends at ${at}. You’ll be asked to sign in again then.`;
      $('#toast').classList.remove('hidden');
      clearTimeout(onMacClipboard.t);
      break;
    }
  }
}

// <video> path watchdog: bytes keep arriving but nothing is decoded (Safari's decoder can
// wedge after a long dip). Three seconds of that: a fresh connection.
const stallChk = { pc: null, bytes: 0, dec: 0, n: 0 };
function checkDecodeStall() {
  if (!pc || !rtcLive || directOn) { stallChk.n = 0; return; }
  const conn = pc;
  conn.getStats().then((rep) => rep.forEach((r) => {
    if (r.type !== 'inbound-rtp' || r.kind !== 'video' || conn !== pc) return;
    const fresh = stallChk.pc !== conn;
    const stuck = !fresh && r.bytesReceived - stallChk.bytes > 20000 && r.framesDecoded === stallChk.dec;
    Object.assign(stallChk, { pc: conn, bytes: r.bytesReceived, dec: r.framesDecoded, n: stuck ? stallChk.n + 1 : 0 });
    if (stallChk.n >= 3) {
      stallChk.n = 0;
      dlog('decoder stalled: video arriving, nothing decoded for 3 s');
      reofferRTC();
    }
  })).catch(() => {});
}

setInterval(() => {
  send({ t: 'ping', at: performance.now() });
  checkDecodeStall();
  stats.fps = stats.frames; stats.frames = 0;
  if (stats.rec) recordStats();
  if (document.body.dataset.state === 'on') {
    if (!document.body.classList.contains('stale')) {
      const relayed = stats.path && stats.path !== 'direct';
      $('#statusText').textContent = `${stats.rtt} ms · ${stats.fps} fps${relayed ? ' · relayed' : ''}`;
      $('#status').classList.toggle('rtc', document.body.classList.contains('rtc'));
    }
    $('#status').title = `${stats.path || 'unknown path'} · ${hevc ? 'HEVC' : 'H.264'} · ${stats.fps} fps · ${(stats.kbps / 1000).toFixed(1)} Mbps${stats.scale < 1 ? ` · ${Math.round(stats.scale * 100)}% res` : ''}`;
  }
}, 1000);

// Measurement mode, switched on from the Mac only (control socket "recordViewer"):
// report what this browser actually receives, decodes and shows, once a second.
// Counters are cumulative; the Mac logs them as they come.
function recordStats() {
  const base = { t: 'vstats', shown: stats.fps, rtt: stats.rtt, rtc: document.body.classList.contains('rtc'),
    vis: document.visibilityState, ua: navigator.userAgent.slice(0, 120) };
  if (!pc) { send(base); return; }
  pc.getStats().then((rep) => {
    rep.forEach((r) => {
      if (r.type === 'inbound-rtp' && r.kind === 'video') {
        for (const k of ['framesReceived', 'framesDecoded', 'framesDropped', 'keyFramesDecoded', 'framesPerSecond',
          'frameWidth', 'frameHeight', 'freezeCount', 'totalFreezesDuration', 'pauseCount', 'totalPausesDuration',
          'jitter', 'jitterBufferDelay', 'jitterBufferEmittedCount', 'jitterBufferTargetDelay', 'totalDecodeTime',
          'totalProcessingDelay', 'totalInterFrameDelay', 'totalSquaredInterFrameDelay', 'packetsReceived',
          'packetsLost', 'bytesReceived', 'nackCount', 'pliCount', 'firCount', 'decoderImplementation']) {
          if (r[k] !== undefined) base[k] = r[k];
        }
      } else if (r.type === 'candidate-pair' && r.nominated && r.state === 'succeeded') {
        base.pairRtt = r.currentRoundTripTime;
        base.availIn = r.availableIncomingBitrate;
      }
    });
    send(base);
  }).catch(() => send(base));
}

// ---------- lock screen ----------
// Capture and simulated typing can't reach macOS's lock screen, but the Mac's own
// Screen Sharing can. So: sign in to Screen Sharing (over the same tailnet-only
// connection), type the password into the lock screen, hang up, resume the fast stream.
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function setLocked(v) {
  const wasLocked = locked;
  locked = v;
  document.body.classList.toggle('locked', v);
  $('#unlock').classList.toggle('hidden', !v);
  if (v) {
    $('#unlockErr').textContent = '';
    kbd.blur();
  } else if (wasLocked) {
    ws?.close();   // fresh capture of the unlocked desktop (reconnects right away)
  }
}

async function unlockMac(password) {
  const [{ default: RFB }, { default: KeyTable }, { default: keysyms }] = await Promise.all([
    import('./novnc/core/rfb.js'), import('./novnc/core/input/keysym.js'), import('./novnc/core/input/keysymdef.js'),
  ]);
  const holder = document.createElement('div');
  holder.style.cssText = 'position:fixed;left:-10px;top:-10px;width:1px;height:1px;overflow:hidden';
  document.body.append(holder);
  // hold=1: the Mac keeps this connection while you view, or macOS would lock again.
  const url = new URL('websockify?hold=1', location.href);
  url.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';

  await new Promise((resolve, reject) => {
    const rfb = new RFB(holder, url.href, { credentials: { username: caps.user, password } });
    let settled = false;
    const finish = (err) => {
      if (settled) return;
      settled = true;
      try { rfb.disconnect(); } catch {}
      holder.remove();
      err ? reject(err) : resolve();
    };
    rfb.addEventListener('securityfailure', () => finish(new Error('Wrong password.')));
    rfb.addEventListener('credentialsrequired', () => finish(new Error('Wrong password.')));
    rfb.addEventListener('disconnect', () => finish(new Error('Screen Sharing is off on the Mac, so it can’t be unlocked remotely.')));
    rfb.addEventListener('connect', async () => {
      rfb.sendKey(KeyTable.XK_Shift_L, 'ShiftLeft');   // wake the display, reveal the password field
      await sleep(900);
      for (const ch of password) rfb.sendKey(keysyms.lookup(ch.codePointAt(0)));
      rfb.sendKey(KeyTable.XK_Return, 'Enter');
      await sleep(1200);
      finish();
    });
    setTimeout(() => finish(new Error('The Mac didn’t answer.')), 15000);
  });
}

$('#unlock').addEventListener('submit', async (e) => {
  e.preventDefault();
  const pw = $('#macPw').value;
  if (!pw) return;
  $('#unlockBtn').disabled = true;
  $('#unlockBtn').textContent = 'Unlocking…';
  $('#unlockErr').textContent = '';
  try {
    await unlockMac(pw);
    for (let i = 0; i < 20 && locked; i++) await sleep(250);   // wait for the Mac to report it
    if (locked) $('#unlockErr').textContent = 'Still locked. Check the password and try again.';
  } catch (err) {
    $('#unlockErr').textContent = err.message;
  } finally {
    $('#macPw').value = '';
    $('#unlockBtn').disabled = false;
    $('#unlockBtn').textContent = 'Unlock';
  }
});

// ---------- displays ----------
// A Mac with more than one display gets a picker in the panel. Switching is live: the
// stream restarts on the other display and picks up there without reconnecting.
let displays = [];
let shownDisplay = 0;

function displayLabel(d) {
  if (d.builtin) return 'Built-in';
  return d.name.length > 14 ? d.name.slice(0, 13) + '…' : d.name;
}

function markDisplays() {
  markExtend();
  const seg = $('#displaySeg');
  $('#displayRow').classList.toggle('hidden', displays.length < 2);
  seg.replaceChildren(...displays.map((d) => {
    const b = document.createElement('button');
    b.textContent = displayLabel(d);
    b.title = `${d.name} · ${d.w}×${d.h}`;
    b.dataset.display = d.id;
    b.classList.toggle('on', d.id === shownDisplay);
    return b;
  }));
}

function chooseDisplay(id) {
  settings.display = id;
  store.set('display', id);
  shownDisplay = id;
  markDisplays();
  view.z = 1;
  sendStart();   // the Mac switches capture, input and cursor over to that display
}

// ---------- view: fit, zoom and pan ----------
const view = { z: 1, x: 0, y: 0 };   // zoom factor and top-left offset in CSS px
const viewArea = { x: 0, y: 0, width: innerWidth, height: innerHeight };
const cursor = { x: 0.5, y: 0.5 };   // remote cursor, normalised 0..1
const screenPts = { w: 1440, h: 900 }; // the Mac's screen size in points
const cursorShape = { w: 0, h: 0, hx: 0, hy: 0 };
let lastLocalMove = 0;
let macCursor = null;   // latest position reported by the Mac
let settleTimer = 0;

// The Mac's position is the truth, but while you're moving we trust our prediction.
// The latest report is kept and applied once movement settles, so we never miss the final one.
function settleCursor() {
  clearTimeout(settleTimer);
  if (!macCursor) return;
  const wait = 250 - (performance.now() - lastLocalMove);
  if (wait > 0) { settleTimer = setTimeout(settleCursor, wait + 5); return; }
  cursor.x = macCursor.x; cursor.y = macCursor.y;
  macCursor = null;
  drawCursor();
  followCursor();
}
const cursorEl = document.createElement('img');
cursorEl.id = 'cursor';
cursorEl.alt = '';
document.body.append(cursorEl);

// ---------- local cursor ----------
// The pointer is drawn here, not in the video, so it moves the instant your finger does.
function setCursorImage(ev) {
  Object.assign(cursorShape, { w: ev.w, h: ev.h, hx: ev.hx, hy: ev.hy });
  cursorEl.src = 'data:image/png;base64,' + ev.png;
  drawCursor();
}

function drawCursor() {
  if (!canvas.width || !cursorShape.w) return;
  // The Mac's pointer is on another display: nothing to draw here.
  cursorEl.style.visibility = cursor.x < 0 || cursor.x > 1 || cursor.y < 0 || cursor.y > 1 ? 'hidden' : '';
  const s = baseScale() * view.z;
  const ptToPx = (canvas.width / screenPts.w) * s;   // Mac points → CSS px on this screen
  const x = view.x + cursor.x * canvas.width * s - cursorShape.hx * ptToPx;
  const y = view.y + cursor.y * canvas.height * s - cursorShape.hy * ptToPx;
  cursorEl.style.width = `${cursorShape.w * ptToPx}px`;
  cursorEl.style.height = `${cursorShape.h * ptToPx}px`;
  cursorEl.style.transform = `translate3d(${x}px, ${y}px, 0)`;
}

// Move the local cursor right away (trackpad: relative in Mac points; touch/mouse: absolute).
// Not when view only: the cursor is the Mac's, wherever its owner moves it.
function predictRel(dx, dy) {
  if (caps.viewOnly) return;
  cursor.x = Math.min(1, Math.max(0, cursor.x + dx / screenPts.w));
  cursor.y = Math.min(1, Math.max(0, cursor.y + dy / screenPts.h));
  lastLocalMove = performance.now();
  drawCursor();
  followCursor();
  settleCursor();
}
function predictAbs(p) {
  if (caps.viewOnly) return;
  cursor.x = p.x; cursor.y = p.y;
  lastLocalMove = performance.now();
  drawCursor();
  settleCursor();
}

function baseScale() {
  return Math.min(viewArea.width / (canvas.width || 1), viewArea.height / (canvas.height || 1));
}

function layout() {
  const s = baseScale() * view.z;
  const w = canvas.width * s, h = canvas.height * s;
  // Center when smaller than the screen, otherwise keep the content covering it.
  const { x, y, width, height } = viewArea;
  view.x = w <= width ? x + (width - w) / 2 : Math.min(x, Math.max(x + width - w, view.x));
  view.y = h <= height ? y + (height - h) / 2 : Math.min(y, Math.max(y + height - h, view.y));
  canvas.style.transform = `translate(${view.x}px, ${view.y}px) scale(${s})`;
  video.style.width = `${canvas.width}px`;
  video.style.height = `${canvas.height}px`;
  video.style.transform = canvas.style.transform;
  placeSpaceArrows(w);
  drawCursor();
}

// Put the ‹ › Space arrows in the empty side margins when there is room, else at the edges.
function placeSpaceArrows(shownWidth) {
  const gutter = view.z === 1 ? (viewArea.width - shownWidth) / 2 : 0;
  const roomy = gutter >= 52;
  document.body.classList.toggle('roomy', roomy);
  const left = roomy ? Math.max(4, gutter / 2 - 22) : 6;
  // Measured from the picture's area (the keyboard row can shrink it).
  const fromLeft = viewArea.x, fromRight = innerWidth - viewArea.x - viewArea.width;
  $('#spacePrev').style.left = `calc(${fromLeft + left}px + env(safe-area-inset-left, 0px) * ${roomy || fromLeft ? 0 : 1})`;
  $('#spaceNext').style.right = `calc(${fromRight + left}px + env(safe-area-inset-right, 0px) * ${roomy || fromRight ? 0 : 1})`;
  for (const el of [$('#spacePrev'), $('#spaceNext')]) el.style.top = `${viewArea.y + viewArea.height / 2}px`;
}
addEventListener('resize', fitViewport);

function zoomAt(newZ, cx, cy) {
  const old = baseScale() * view.z;
  view.z = Math.min(6, Math.max(1, newZ));
  const s = baseScale() * view.z;
  view.x = cx - (cx - view.x) * (s / old);
  view.y = cy - (cy - view.y) * (s / old);
  layout();
}

// When zoomed in with the trackpad, keep the cursor in view.
function followCursor() {
  if (view.z === 1 || settings.mode !== 'trackpad') return;
  const s = baseScale() * view.z;
  const px = view.x + cursor.x * canvas.width * s;
  const py = view.y + cursor.y * canvas.height * s;
  const { x, y, width, height } = viewArea;
  const mx = width * 0.2, my = height * 0.2;
  if (px < x + mx) view.x += x + mx - px; else if (px > x + width - mx) view.x -= px - (x + width - mx);
  if (py < y + my) view.y += y + my - py; else if (py > y + height - my) view.y -= py - (y + height - my);
  layout();
}

// Screen point → remote position (0..1)
function toRemote(clientX, clientY) {
  const s = baseScale() * view.z;
  return {
    x: Math.min(1, Math.max(0, (clientX - view.x) / (canvas.width * s))),
    y: Math.min(1, Math.max(0, (clientY - view.y) / (canvas.height * s))),
  };
}

// ---------- modifiers ----------
const sticky = new Set();
function mods() {
  const m = [...sticky];
  sticky.clear();
  document.querySelectorAll('[data-mod]').forEach((b) => b.classList.remove('active'));
  return m;
}

// ---------- clicks ----------
// A click aimed at a spot (touch mode) carries that spot, so it can't land anywhere else.
let lastClick = { at: 0, n: 0 };
function click(button = 0, at) {
  const now = performance.now();
  const n = button === 0 && now - lastClick.at < 400 ? Math.min(3, lastClick.n + 1) : 1;
  lastClick = { at: now, n };
  send({ t: 'click', b: button, n, m: mods(), ...at });
}

// ---------- touch gestures ----------
// Trackpad mode:  1 finger moves the cursor · tap = click · hold or tap-then-drag = drag
// Touch mode:     tap where you want to click · drag = drag · hold = right-click
// Both:           2-finger tap = right-click · 2-finger drag = scroll · pinch = zoom
//                 3-finger swipe up/down = Mission Control / App Exposé · left/right = switch Spaces
//                 3-finger tap = keyboard
const g = { active: false };

function touchInfo(list) {
  let x = 0, y = 0;
  for (const t of list) { x += t.clientX; y += t.clientY; }
  x /= list.length; y /= list.length;
  let dist = 0;
  if (list.length >= 2) dist = Math.hypot(list[0].clientX - list[1].clientX, list[0].clientY - list[1].clientY);
  return { x, y, dist, n: list.length };
}

// Trackpad-style scrolling: the Mac gets gesture phases while fingers are down, then a
// decaying momentum tail after they lift, so apps glide and rubber-band natively.
let momentumRaf = 0;
function startMomentum(vx, vy) {   // px per ms
  if (Math.hypot(vx, vy) < 0.2) return;
  let last = performance.now(), first = true;
  const step = (now) => {
    const dt = Math.min(34, now - last);
    last = now;
    send({ t: 'scroll', dx: vx * dt, dy: vy * dt, mo: first ? 'begin' : 'continue' });
    first = false;
    const decay = Math.pow(0.9965, dt);   // close to iOS's normal deceleration
    vx *= decay; vy *= decay;
    if (Math.hypot(vx, vy) < 0.02) { momentumRaf = 0; send({ t: 'scroll', dx: 0, dy: 0, mo: 'end' }); return; }
    momentumRaf = requestAnimationFrame(step);
  };
  momentumRaf = requestAnimationFrame(step);
}
function stopMomentum() {
  if (!momentumRaf) return;
  cancelAnimationFrame(momentumRaf);
  momentumRaf = 0;
  send({ t: 'scroll', dx: 0, dy: 0, mo: 'end' });
}

surface.addEventListener('touchstart', (e) => {
  e.preventDefault();
  stopMomentum();   // touching again catches the glide, like on a real trackpad
  const t = touchInfo(e.touches);
  const now = performance.now();
  if (!g.active) {
    Object.assign(g, {
      active: true, start: now, maxN: t.n, moved: false, mode: null,
      sx: t.x, sy: t.y, lx: t.x, ly: t.y, lt: now,
      tapDrag: settings.mode === 'trackpad' && now - (g.lastTapEnd || 0) < 280, lastP: null,
    });
    clearTimeout(g.longTimer);
    g.longTimer = setTimeout(onLongPress, LONG_PRESS_MS);
  } else {
    clearTimeout(g.longTimer);
  }
  g.maxN = Math.max(g.maxN, t.n);
  if (t.n >= 2) {   // re-anchor multi-finger gestures
    Object.assign(g, { sx: t.x, sy: t.y, lx: t.x, ly: t.y, sdist: t.dist, sz: view.z, mode: g.mode === 'drag' ? 'drag' : null });
  }
}, { passive: false });

function onLongPress() {
  if (!g.active || g.moved || g.maxN !== 1) return;
  if (settings.mode === 'trackpad') {
    g.mode = 'drag';
    send({ t: 'btn', b: 0, down: true, n: 1, m: mods() });
  } else {
    click(1, toRemote(g.sx, g.sy));
    g.mode = 'done';
  }
  navigator.vibrate?.(10);
}

surface.addEventListener('touchmove', (e) => {
  e.preventDefault();
  if (!g.active) return;
  const t = touchInfo(e.touches);
  const now = performance.now();
  const dx = t.x - g.lx, dy = t.y - g.ly, dt = Math.max(1, now - g.lt);
  if (!g.moved && Math.hypot(t.x - g.sx, t.y - g.sy) > MOVE_SLOP) { g.moved = true; clearTimeout(g.longTimer); }

  if (t.n === 1 && g.maxN === 1) {
    if (settings.mode === 'trackpad') {
      if (g.tapDrag && g.moved && !g.mode) { g.mode = 'drag'; send({ t: 'btn', b: 0, down: true, n: 1 }); }
      if (g.moved || g.mode === 'drag') {
        const v = Math.hypot(dx, dy) / dt;                 // px per ms
        const gain = settings.speed * (1 + Math.min(2.5, v * 0.9));
        send({ t: 'rel', dx: dx * gain, dy: dy * gain });
        predictRel(dx * gain, dy * gain);
      }
    } else if (g.moved && g.mode !== 'done') {
      const p = toRemote(t.x, t.y);
      if (!g.mode) {
        send({ t: 'btn', b: 0, down: true, n: 1, m: mods(), ...toRemote(g.sx, g.sy) });
        g.mode = 'drag';
      }
      send({ t: 'abs', x: p.x, y: p.y });
      predictAbs(p);
      g.lastP = p;
    }
  } else if (t.n === 2) {
    if (!g.mode) {
      const ratio = t.dist / (g.sdist || 1);
      if (Math.abs(ratio - 1) > 0.12) g.mode = 'pinch';
      else if (Math.hypot(t.x - g.sx, t.y - g.sy) > MOVE_SLOP) {
        g.mode = 'scroll';
        g.samples = [];
        send({ t: 'scroll', dx: 0, dy: 0, ph: 'begin' });
      }
    }
    if (g.mode === 'scroll') {
      const k = SCROLL_GAIN * (settings.natural ? 1 : -1);
      send({ t: 'scroll', dx: dx * k, dy: dy * k, ph: 'change' });
      g.samples.push({ t: now, dx: dx * k, dy: dy * k });
      while (g.samples.length && now - g.samples[0].t > 100) g.samples.shift();
    } else if (g.mode === 'pinch') {
      zoomAt(g.sz * (t.dist / (g.sdist || 1)), t.x, t.y);
      view.x += dx; view.y += dy;   // pinch also pans
      layout();
    }
  } else if (t.n >= 3) {
    g.mode = 'three';
  }
  g.lx = t.x; g.ly = t.y; g.lt = now;
}, { passive: false });

function endTouch(e) {
  e.preventDefault();
  if (!g.active || e.touches.length > 0) return;
  clearTimeout(g.longTimer);
  const dur = performance.now() - g.start;

  if (g.mode === 'scroll') {
    send({ t: 'scroll', dx: 0, dy: 0, ph: 'end' });
    // Fling velocity from the last ~100 ms of movement.
    const smp = g.samples.filter((p) => performance.now() - p.t < 120);
    if (smp.length >= 2) {
      const span = Math.max(16, smp[smp.length - 1].t - smp[0].t);
      const sx = smp.reduce((a, p) => a + p.dx, 0), sy = smp.reduce((a, p) => a + p.dy, 0);
      startMomentum(sx / span, sy / span);
    }
  } else if (g.mode === 'drag') {
    send({ t: 'btn', b: 0, down: false, n: 1, ...(settings.mode === 'touch' && g.lastP) });
  } else if (g.maxN === 1 && !g.moved && !g.mode && dur < LONG_PRESS_MS) {
    if (settings.mode === 'touch') {
      const p = toRemote(g.sx, g.sy);
      predictAbs(p);
      click(0, p);
    } else click(0);
    g.lastTapEnd = performance.now();
  } else if (g.maxN === 2 && !g.mode && dur < TAP_MS * 1.6) {
    click(1);
  } else if (g.maxN >= 3) {
    const dx = g.lx - g.sx, dy = g.ly - g.sy;
    if (Math.hypot(dx, dy) < 30) toggleKeyboard();
    else if (Math.abs(dy) > Math.abs(dx)) send({ t: 'key', k: dy < 0 ? 'up' : 'down', m: ['ctrl'] });
    else send({ t: 'key', k: dx > 0 ? 'left' : 'right', m: ['ctrl'] });
  }
  g.active = false;
}
surface.addEventListener('touchend', endTouch, { passive: false });
surface.addEventListener('touchcancel', (e) => {
  e.preventDefault();
  if (!g.active) return;
  clearTimeout(g.longTimer);
  if (g.mode === 'scroll') send({ t: 'scroll', dx: 0, dy: 0, ph: 'cancel' });
  else if (g.mode === 'drag') send({ t: 'btn', b: 0, down: false, n: 1, ...(settings.mode === 'touch' && g.lastP) });
  g.active = false;
}, { passive: false });
document.addEventListener('gesturestart', (e) => e.preventDefault());

// ---------- real mouse / trackpad (iPad with trackpad, laptops) ----------
// Browsers deliver one pointermove per screen refresh; a mouse reports more often. The points
// in between (coalesced) go to the Mac too, so strokes in drawing apps follow the hand rather
// than joining the dots, at most four per event. The local cursor is drawn where the browser
// predicts the pointer will be: for display only, the Mac only ever gets real positions.
surface.addEventListener('pointermove', (e) => {
  if (e.pointerType !== 'mouse') return;
  const pts = e.getCoalescedEvents?.() || [];
  for (const c of pts.length > 1 ? pts.slice(-4) : [e]) {
    const p = toRemote(c.clientX, c.clientY);
    send({ t: 'abs', x: p.x, y: p.y });
  }
  const ahead = e.getPredictedEvents?.().at?.(-1) || e;
  predictAbs(toRemote(ahead.clientX, ahead.clientY));
});
// Pointer events carry no click count (their detail is always 0), so double and triple
// clicks are counted here, the way macOS does: the same button again, soon, close by.
// The Mac needs the count to see a double-click (open a file, select a word, full screen).
const mouseClicks = { b: -1, at: 0, x: 0, y: 0, n: 0 };
function mouseClickCount(b, e) {
  const c = mouseClicks, now = performance.now();
  const again = b === c.b && now - c.at < 500 && Math.hypot(e.clientX - c.x, e.clientY - c.y) < 6;
  Object.assign(c, { b, at: now, x: e.clientX, y: e.clientY, n: again ? Math.min(3, c.n + 1) : 1 });
  return c.n;
}
const mouseButton = (e) => (e.button === 2 ? 1 : e.button === 1 ? 2 : 0);
surface.addEventListener('pointerdown', (e) => {
  if (e.pointerType !== 'mouse') return;
  surface.setPointerCapture(e.pointerId);
  const b = mouseButton(e);
  send({ t: 'btn', b, down: true, n: mouseClickCount(b, e), m: physicalMods(e), ...toRemote(e.clientX, e.clientY) });
});
surface.addEventListener('pointerup', (e) => {
  if (e.pointerType !== 'mouse') return;
  const b = mouseButton(e);
  send({ t: 'btn', b, down: false, n: b === mouseClicks.b ? mouseClicks.n : 1, m: physicalMods(e), ...toRemote(e.clientX, e.clientY) });
});
surface.addEventListener('contextmenu', (e) => e.preventDefault());
surface.addEventListener('wheel', (e) => {
  e.preventDefault();
  if (e.ctrlKey) { zoomAt(view.z * Math.exp(-e.deltaY / 200), e.clientX, e.clientY); return; }   // trackpad pinch
  const k = e.deltaMode === 1 ? 16 : 1;
  send({ t: 'scroll', dx: -e.deltaX * k, dy: -e.deltaY * k });
}, { passive: false });

function physicalMods(e) {
  const m = mods();
  if (e.metaKey) m.push('cmd');
  if (e.altKey) m.push('opt');
  if (e.ctrlKey) m.push('ctrl');
  if (e.shiftKey) m.push('shift');
  return m;
}

// ---------- keyboard ----------
const kbd = $('#kbd');
const KEY_NAMES = {
  Enter: 'return', Tab: 'tab', Escape: 'esc', Backspace: 'backspace', Delete: 'delete', ' ': 'space',
  ArrowLeft: 'left', ArrowRight: 'right', ArrowUp: 'up', ArrowDown: 'down',
  Home: 'home', End: 'end', PageUp: 'pageup', PageDown: 'pagedown',
  F1: 'f1', F2: 'f2', F3: 'f3', F4: 'f4', F5: 'f5', F6: 'f6', F7: 'f7', F8: 'f8', F9: 'f9', F10: 'f10', F11: 'f11', F12: 'f12',
  F13: 'f13', F14: 'f14', F15: 'f15', F16: 'f16', F17: 'f17', F18: 'f18', F19: 'f19',
  Help: 'help', Insert: 'help', Clear: 'kpclear', CapsLock: 'capslock', Fn: 'fn',
};
// The keypad goes by position: its e.key is just "1", but the Mac has keypad keys of its own.
const CODE_NAMES = {
  Numpad0: 'kp0', Numpad1: 'kp1', Numpad2: 'kp2', Numpad3: 'kp3', Numpad4: 'kp4',
  Numpad5: 'kp5', Numpad6: 'kp6', Numpad7: 'kp7', Numpad8: 'kp8', Numpad9: 'kp9',
  NumpadDecimal: 'kp.', NumpadAdd: 'kp+', NumpadSubtract: 'kp-', NumpadMultiply: 'kp*', NumpadDivide: 'kp/',
  NumpadEqual: 'kp=', NumpadEnter: 'kpenter', NumLock: 'kpclear',   // a Mac's Clear key reports NumLock
};
function keyName(e) {
  const kp = CODE_NAMES[e.code];
  // Only while it types (Num Lock off elsewhere makes it arrows and Home/End: those go by name).
  if (kp && (e.key.length === 1 || e.key === 'Enter' || e.key === 'Clear')) return kp;
  return KEY_NAMES[e.key];
}

// Caps Lock goes to the Mac as one toggle per press. Browsers on a Mac send its keydown when it
// turns on and its keyup when it turns off (elsewhere both, each press), so follow the state.
let capsOn = null;   // this keyboard's Caps Lock, as last seen
function capsPressed(e) {
  const now = e.getModifierState?.('CapsLock');
  if (now === undefined) return e.type === 'keydown';
  const changed = capsOn === null ? e.type === 'keydown' : now !== capsOn;
  capsOn = now;
  return changed;
}

function sendKey(k, extra = []) {
  send({ t: 'key', k, m: [...new Set([...mods(), ...extra])] });
}

function sendText(s) {
  if (sticky.size && s.length === 1) sendKey(s);   // e.g. ⌘ then "c"
  else send({ t: 'text', s });
}

// Physical keyboards (iPad Magic Keyboard, laptops) and special keys
document.addEventListener('keydown', (e) => {
  if (e.target.closest?.('#more, #unlock')) return;   // typing into our own panel or the unlock field
  // An input method is composing (CJK, accents): its text arrives on compositionend below.
  if (e.isComposing || e.keyCode === 229 || e.key === 'Process') return;
  if (e.key === 'CapsLock') {
    e.preventDefault();
    if (capsPressed(e)) send({ t: 'key', k: 'capslock', m: [] });
    return;
  }
  if (e.getModifierState) capsOn = e.getModifierState('CapsLock');
  const named = keyName(e);
  const chord = e.metaKey || e.ctrlKey || e.altKey;
  const fromSoftKbd = e.target === kbd;
  // The on-screen keyboard's text, Enter and Backspace arrive via beforeinput below.
  if (fromSoftKbd && !chord && (!named || ['return', 'backspace', 'space'].includes(named))) return;
  if (!named && !chord && e.key.length !== 1) return;
  e.preventDefault();
  const m = [];
  if (e.metaKey) m.push('cmd');
  if (e.altKey) m.push('opt');
  if (e.ctrlKey) m.push('ctrl');
  if (e.shiftKey && (named || chord)) m.push('shift');
  // Held down on the Mac until it's let go here (games, hold-to-repeat). The Mac presses the
  // real key, Shift+> included, so shortcuts work.
  const k = named || (chord ? (e.altKey ? keyOf(e) : e.key.toLowerCase()) : e.key);
  if (e.repeat && !heldKeys.has(e.code)) return;
  const all = [...new Set([...mods(), ...m])];
  if (k === 'v' && (/Mac/.test(navigator.platform) ? e.metaKey : e.ctrlKey) && !e.repeat && !fromSoftKbd && clipShared() && !watching) {
    // Paste: this computer's clipboard goes to the Mac first, then the keys are pressed
    // there (waiting at most a moment, e.g. while the browser asks the first time).
    const press = () => { send({ t: 'key', k, m: all, down: true }); send({ t: 'key', k, m: all, down: false }); };
    Promise.race([clipPush(true), new Promise((r) => setTimeout(r, 1500))]).then(press, press);
    return;
  }
  heldKeys.set(e.code, { k, m: all });
  send({ t: 'key', k, m: all, down: true, rep: e.repeat });
});
// Let go by key position: e.key can differ by then (Shift let go first: ">" comes up as ".").
const heldKeys = new Map();
document.addEventListener('keyup', (e) => {
  if (e.key === 'CapsLock' && !e.target.closest?.('#more, #unlock')) {
    if (capsPressed(e)) send({ t: 'key', k: 'capslock', m: [] });
    return;
  }
  const h = heldKeys.get(e.code);
  if (!h) return;
  heldKeys.delete(e.code);
  send({ t: 'key', k: h.k, m: h.m, down: false });
});
function releaseKeys() {
  for (const h of heldKeys.values()) send({ t: 'key', k: h.k, m: h.m, down: false });
  heldKeys.clear();
}
addEventListener('blur', releaseKeys);   // a keyup that happens in another window never arrives

// The key itself, for Option chords: e.key is then what Option makes (⌥E gives a dead key).
const CODE_KEYS = {
  Minus: '-', Equal: '=', BracketLeft: '[', BracketRight: ']', Backslash: '\\', Semicolon: ';',
  Quote: "'", Comma: ',', Period: '.', Slash: '/', Backquote: '`',
};
function keyOf(e) {
  const c = e.code || '';
  if (/^Key[A-Z]$/.test(c)) return c[3].toLowerCase();
  if (/^Digit\d$/.test(c)) return c[5];
  return CODE_KEYS[c] || e.key.toLowerCase();
}

// iOS may skip deletion events when the textarea is empty. Keep a local sentinel
// before the caret so Backspace (including hold-to-delete) always has text to delete.
// Only the user's edit is forwarded; the sentinel never goes to the Mac.
const KBD_SENTINEL = '\u200B';
function resetKeyboardInput() {
  kbd.value = KBD_SENTINEL;
  kbd.setSelectionRange(KBD_SENTINEL.length, KBD_SENTINEL.length);
}

// Input methods (Japanese, Chinese, Korean, and phone keyboards that compose words) edit the
// field while composing: leave it alone until compositionend, then send what was committed.
let composing = false;
let committed = null;   // text just sent from compositionend; some browsers insert it again after
kbd.addEventListener('compositionstart', () => { composing = true; });
kbd.addEventListener('compositionend', (e) => {
  composing = false;
  const s = e.data || '';
  if (s) sendText(s);
  committed = s;
  // Reset once this event is over, unless the next composition has begun (Hangul commits a
  // syllable and starts the next one with the same key).
  setTimeout(() => {
    committed = null;
    if (!composing) resetKeyboardInput();
  });
});

kbd.addEventListener('beforeinput', (e) => {
  if (composing || e.isComposing || /Composition/.test(e.inputType)) return;
  e.preventDefault();
  switch (e.inputType) {
    case 'insertText':
    case 'insertReplacementText':
    case 'insertFromPaste': {
      const s = e.data ?? e.dataTransfer?.getData('text/plain') ?? '';
      if (s && s === committed && e.inputType === 'insertText') { committed = null; break; }   // sent already
      if (s) sendText(s);
      break;
    }
    case 'insertLineBreak':
    case 'insertParagraph': sendKey('return'); break;
    case 'deleteContentBackward': sendKey('backspace'); break;
    case 'deleteWordBackward': sendKey('backspace', ['opt']); break;
  }
  resetKeyboardInput();
});
// Some keyboard edits aren't cancelable: restore the sentinel after the native edit
// too, without forwarding it a second time.
kbd.addEventListener('input', (e) => { if (!composing && !e.isComposing) resetKeyboardInput(); });
// The extra keys row (and the room made for it) shows only once an on-screen keyboard has
// actually come up: with a hardware keyboard (laptop, iPad keyboard) none does, and the
// row would only shrink the screen. fitViewport() checks on every viewport resize.
const SOFT_KBD_MIN = 120;   // px the visible area must lose to count as an on-screen keyboard
kbd.addEventListener('focus', () => {
  resetKeyboardInput();
  fitViewport();
});
kbd.addEventListener('blur', () => {
  fitViewport();
});

function toggleKeyboard() {
  document.activeElement === kbd ? kbd.blur() : kbd.focus();
}

// Fit the screen and its input coordinates into the visible area above the keyboard.
// The toolbar floats on top: drag it anywhere, or fold it down to its grip.
// Both WebRTC video and the canvas fallback use the same transform.
function fitViewport() {
  const vv = window.visualViewport;
  const x = vv?.offsetLeft || 0, y = vv?.offsetTop || 0;
  const width = vv?.width || innerWidth, height = vv?.height || innerHeight;
  const kbOffset = Math.max(0, innerHeight - height - y);
  document.documentElement.style.setProperty('--kb-offset', `${kbOffset}px`);
  document.body.classList.toggle('kbd-open', document.activeElement === kbd && kbOffset >= SOFT_KBD_MIN);
  let left = x, top = y, right = x + width, bottom = y + height;
  const keys = $('#keys').getBoundingClientRect();
  if (keys.height) bottom = Math.min(bottom, keys.top - 6);
  Object.assign(viewArea, { x: left, y: top, width: Math.max(1, right - left), height: Math.max(1, bottom - top) });
  placeBar();
  layout();
  followCursor();
}

// Put the toolbar where it was left, kept whole on screen and above the keyboard row.
function placeBar() {
  const bar = $('#bar'), r = bar.getBoundingClientRect();
  if (!r.width) return;
  const vv = window.visualViewport;
  const minX = (vv?.offsetLeft || 0) + 8, maxX = minX - 16 + (vv?.width || innerWidth) - r.width;
  const minY = (vv?.offsetTop || 0) + 8, maxY = viewArea.y + viewArea.height - 6 - r.height;
  const at = settings.barAt || { x: 0.5, y: 1 };
  const x = Math.min(Math.max(minX, at.x * innerWidth - r.width / 2), Math.max(minX, maxX));
  const y = Math.min(Math.max(minY, at.y * innerHeight - r.height / 2), Math.max(minY, maxY));
  bar.style.left = `${x}px`;
  bar.style.top = `${y}px`;
}
window.visualViewport?.addEventListener('resize', fitViewport);
window.visualViewport?.addEventListener('scroll', fitViewport);
// The bar and the keys row show and hide with the connection, lock and pill: re-fit whenever they do.
if (window.ResizeObserver) {
  const ro = new ResizeObserver(() => fitViewport());
  ro.observe($('#bar'));
  ro.observe($('#keys'));
}
fitViewport();

// ---------- no page zoom ----------
// iOS Safari ignores user-scalable=no, so a pinch on the toolbar or menu would zoom the
// whole page and leave it stuck. Block that; pinch only ever zooms the Mac screen.
for (const t of ['gesturestart', 'gesturechange', 'gestureend']) {
  document.addEventListener(t, (e) => e.preventDefault(), { passive: false });
}
document.addEventListener('touchmove', (e) => {
  if (e.touches.length > 1 || (e.scale && e.scale !== 1)) e.preventDefault();
}, { passive: false });
let lastTouchEnd = 0;
document.addEventListener('touchend', (e) => {   // no double-tap-to-zoom on buttons
  const now = performance.now();
  if (now - lastTouchEnd < 320 && e.target.closest('button, #more')) e.preventDefault();
  lastTouchEnd = now;
}, { passive: false });

// If the page did get zoomed somehow, snap it back.
function resetPageZoom() {
  if (!window.visualViewport || visualViewport.scale <= 1.01) return;
  const m = document.querySelector('meta[name=viewport]');
  const c = m.content;
  m.content = c + ', minimum-scale=1';
  requestAnimationFrame(() => { m.content = c; });
}
window.visualViewport?.addEventListener('resize', () => setTimeout(resetPageZoom, 300));

// ---------- icons ----------
// One line-icon set (24px grid, 1.75 stroke), injected wherever data-icon is set.
const ICON_PATHS = {
  keyboard:     '<rect x="2.5" y="6" width="19" height="12" rx="2.5"/><path d="M6.5 10h.01M10 10h.01M14 10h.01M17.5 10h.01M8 14h8"/>',
  trackpad:     '<rect x="3.5" y="4" width="17" height="16" rx="3"/><path d="M3.5 15.5h17M12 15.5V20"/>',
  touch:        '<path d="M9 11.5V5.5a1.5 1.5 0 0 1 3 0V11m0-1.5a1.5 1.5 0 0 1 3 0V11m0-.5a1.5 1.5 0 0 1 3 0V15a6 6 0 0 1-6 6h-.6a6 6 0 0 1-4.6-2.2L4.5 15.6a1.5 1.5 0 0 1 2.3-1.9L9 16"/>',
  more:         '<circle cx="5.5" cy="12" r="1.2" fill="currentColor"/><circle cx="12" cy="12" r="1.2" fill="currentColor"/><circle cx="18.5" cy="12" r="1.2" fill="currentColor"/>',
  arrowLeft:    '<path d="M19 12H5M11 6l-6 6 6 6"/>',
  arrowRight:   '<path d="M5 12h14M13 6l6 6-6 6"/>',
  arrowUp:      '<path d="M12 19V5M6 11l6-6 6 6"/>',
  arrowDown:    '<path d="M12 5v14M6 13l6 6 6-6"/>',
  chevronLeft:  '<path d="M14.5 5.5L8 12l6.5 6.5"/>',
  chevronRight: '<path d="M9.5 5.5L16 12l-6.5 6.5"/>',
  mission:      '<rect x="3" y="4.5" width="7.5" height="6" rx="1.5"/><rect x="13.5" y="4.5" width="7.5" height="6" rx="1.5"/><rect x="3" y="13.5" width="7.5" height="6" rx="1.5"/><rect x="13.5" y="13.5" width="7.5" height="6" rx="1.5"/>',
  search:       '<circle cx="10.5" cy="10.5" r="6"/><path d="M15 15l5 5"/>',
  apps:         '<rect x="3" y="7" width="12" height="11" rx="2"/><path d="M8 4h11a2 2 0 0 1 2 2v9"/>',
  desktop:      '<rect x="2.5" y="4" width="19" height="13" rx="2"/><path d="M8 20.5h8"/>',
  camera:       '<path d="M3.5 8.5A1.5 1.5 0 0 1 5 7h2.2l1.6-2.2h6.4L16.8 7H19a1.5 1.5 0 0 1 1.5 1.5V18A1.5 1.5 0 0 1 19 19.5H5A1.5 1.5 0 0 1 3.5 18z"/><circle cx="12" cy="13" r="3.5"/>',
  xCircle:      '<circle cx="12" cy="12" r="8.5"/><path d="M9 9l6 6M15 9l-6 6"/>',
  paste:        '<rect x="5" y="4.5" width="14" height="16" rx="2"/><path d="M9 4.5V3.5h6v1"/>',
  copy:         '<rect x="8.5" y="8.5" width="11.5" height="11.5" rx="2"/><path d="M15.5 8.5V6a2 2 0 0 0-2-2H6a2 2 0 0 0-2 2v7.5a2 2 0 0 0 2 2h2.5"/>',
  lock:         '<rect x="5" y="10.5" width="14" height="10" rx="2.5"/><path d="M8.5 10.5V7.5a3.5 3.5 0 0 1 7 0v3"/>',
  prev:         '<path d="M18 6.5v11L10 12zM6 6v12"/>',
  play:         '<path d="M5 6v12l7-6zM15 6.5v11M19 6.5v11"/>',
  next:         '<path d="M6 6.5v11l8-5.5zM18 6v12"/>',
  volDown:      '<path d="M4 9.5h3.5L12 6v12l-4.5-3.5H4zM16 10a3 3 0 0 1 0 4"/>',
  volUp:        '<path d="M4 9.5h3.5L12 6v12l-4.5-3.5H4zM15.5 9.5a3.5 3.5 0 0 1 0 5M18 7a7 7 0 0 1 0 10"/>',
  mute:         '<path d="M4 9.5h3.5L12 6v12l-4.5-3.5H4zM16 10l4 4M20 10l-4 4"/>',
  sunDim:       '<circle cx="12" cy="12" r="3.5"/><path d="M12 5.5v.01M12 18.5v.01M5.5 12h.01M18.5 12h.01M7.4 7.4h.01M16.6 16.6h.01M7.4 16.6h.01M16.6 7.4h.01"/>',
  sun:          '<circle cx="12" cy="12" r="3.5"/><path d="M12 3v2M12 19v2M3 12h2M19 12h2M5.6 5.6L7 7M17 17l1.4 1.4M5.6 18.4L7 17M17 7l1.4-1.4"/>',
  x:            '<path d="M7 7l10 10M17 7L7 17"/>',
  leave:        '<path d="M10 4.5H6A1.5 1.5 0 0 0 4.5 6v12A1.5 1.5 0 0 0 6 19.5h4M14 8l4 4-4 4M18 12H8.5"/>',
  expand:       '<path d="M4 9V4h5M20 9V4h-5M4 15v5h5M20 15v5h-5"/>',
  shrink:       '<path d="M9 4v5H4M15 4v5h5M9 20v-5H4M15 20v-5h5"/>',
  grip:         '<path d="M9 6h.01M15 6h.01M9 12h.01M15 12h.01M9 18h.01M15 18h.01" stroke-width="3"/>',
  extend:       '<rect x="2.5" y="5" width="11" height="8" rx="1.5"/><rect x="10.5" y="9" width="11" height="8" rx="1.5" fill="var(--bg)"/><path d="M7 20h8"/>',
};
function icon(name) {
  return `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${ICON_PATHS[name] || ''}</svg>`;
}
document.querySelectorAll('[data-icon]').forEach((el) => el.insertAdjacentHTML('afterbegin', icon(el.dataset.icon)));

// ---------- clipboard ----------
// iOS only lets a page write the clipboard during a tap, so Mac → phone goes through
// a button (in the panel, or the toast that appears when you copy on the Mac).
let macClip = '';
let clipWaiter = null;

function onMacClipboard(ev) {
  macClip = ev.s;
  if (clipWaiter) { clipWaiter(ev.s); clipWaiter = null; return; }
  if (ev.auto && clipShared() && document.hasFocus()) {
    // Copied on the Mac: it's on this computer's clipboard too, as if it were one machine.
    navigator.clipboard.writeText(ev.s).then(() => { clipAgreed = ev.s; }, () => {});
    return;
  }
  if (ev.auto) {
    $('#toastText').textContent = `Mac copied: ${ev.s.replace(/\s+/g, ' ').slice(0, 60)}`;
    $('#toast').classList.remove('hidden');
    clearTimeout(onMacClipboard.t);
    onMacClipboard.t = setTimeout(() => $('#toast').classList.add('hidden'), 6000);
  }
}

// ---- shared clipboard, on a computer ----
// With a mouse and keyboard (a MacBook driving a Mac mini) the clipboard should simply be
// one: the Mac's copies land here (above), what was copied here is put on the Mac's when
// this tab gets the focus back, and ⌘V / Ctrl+V pastes this computer's clipboard on the
// Mac. Only where the browser lets a page read the clipboard once allowed (Chrome, Edge):
// Safari asks on every read, and phones keep the toast and the panel's buttons.
// Never for view-only watchers: the Mac doesn't send them its clipboard, nor take theirs.
const finePointer = !!window.matchMedia?.('(pointer: fine)').matches;
let clipRead = 'unknown';   // 'granted' | 'prompt' | 'denied' | 'unknown' (can't ask: Safari, Firefox)
let clipAgreed = '';        // the text both clipboards last held: nothing to send again
function clipShared() { return settings.clipSync && finePointer && clipRead !== 'unknown' && !!navigator.clipboard?.readText; }
navigator.permissions?.query({ name: 'clipboard-read' }).then((p) => {
  clipRead = p.state;
  p.onchange = () => { clipRead = p.state; };
  $('#clipSyncItem').classList.toggle('hidden', !finePointer);
}, () => {});
// This computer's clipboard → the Mac's, if it changed. Reads only once allowed (no prompt
// out of nowhere: the first ⌘V or the panel's Paste asks).
async function clipPush(ask) {
  if (!clipShared() || clipRead === 'denied' || (!ask && clipRead !== 'granted') || watching) return;
  try {
    const t = await navigator.clipboard.readText();
    if (t && t !== clipAgreed && t !== macClip) { clipAgreed = t; send({ t: 'clip-set', s: t }); }
  } catch {}
}
window.addEventListener('focus', () => clipPush(false));

function copyToPhone(textPromise) {
  // ClipboardItem accepts a promise, so the write still counts as part of the tap.
  if (window.ClipboardItem && navigator.clipboard?.write) {
    const blob = textPromise.then((t) => new Blob([t], { type: 'text/plain' }));
    return navigator.clipboard.write([new ClipboardItem({ 'text/plain': blob })]);
  }
  return textPromise.then((t) => navigator.clipboard.writeText(t));
}

function flash(msg) {
  $('#toastText').textContent = msg;
  $('#toast').classList.remove('hidden');
  clearTimeout(onMacClipboard.t);
  onMacClipboard.t = setTimeout(() => $('#toast').classList.add('hidden'), 2500);
}

// ---------- guests ----------
// Someone the owner invited: same screen, but no unlocking (that takes the owner's
// password), and with view only nothing that would reach the Mac.
function markGuest() {
  document.body.classList.add('guest');
  document.body.classList.toggle('view-only', !!caps.viewOnly || watching);
  $('#unlock .sub').textContent = 'The Mac is locked. Only its owner can unlock it.';
}

// ---------- files ----------
// A file dropped on the screen (or picked in the panel) is saved in the Mac's Downloads.
// Only that way round: the viewer can't read or open files on the Mac.
async function sendFiles(files) {
  if (caps.viewOnly) return flash('View only: you can’t send files to this Mac');
  for (const f of files) {
    try {
      const name = await upload(f);
      flash(`Sent to the Mac's Downloads: ${name}`);
    } catch (err) {
      flash(`${f.name}: ${err.message}`);
      return;
    }
  }
}

function upload(f) {
  return new Promise((resolve, reject) => {
    const x = new XMLHttpRequest();
    x.open('POST', 'upload?name=' + encodeURIComponent(f.name));
    x.upload.onprogress = (e) => {
      if (!e.lengthComputable) return;
      $('#toastText').textContent = `Sending ${f.name}… ${Math.round((e.loaded / e.total) * 100)}%`;
      $('#toast').classList.remove('hidden');
      clearTimeout(onMacClipboard.t);
    };
    x.onload = () => {
      if (x.status === 200) resolve(JSON.parse(x.responseText).name);
      else reject(new Error(x.responseText.trim() || `failed (${x.status})`));
    };
    x.onerror = () => reject(new Error('the connection dropped'));
    x.send(f);
  });
}

document.addEventListener('dragover', (e) => {
  if (![...(e.dataTransfer?.types || [])].includes('Files')) return;
  e.preventDefault();
  e.dataTransfer.dropEffect = 'copy';
  document.body.classList.add('dropping');
});
document.addEventListener('dragleave', (e) => { if (!e.relatedTarget) document.body.classList.remove('dropping'); });
document.addEventListener('drop', (e) => {
  document.body.classList.remove('dropping');
  if (!e.dataTransfer?.files?.length) return;
  e.preventDefault();
  sendFiles([...e.dataTransfer.files]);
});
$('#filePick').addEventListener('change', (e) => {
  const files = [...e.target.files];
  e.target.value = '';
  openSheet(false);
  sendFiles(files);
});

// ---------- orientation ----------
// The stream is sized for the device's longer side, so rotating needs no reconnect: just re-fit.
function fitMode(mode) {
  view.z = 1;
  if (mode === 'fill' && canvas.width) {   // cover the whole screen, cropping the edges
    const b = baseScale();
    view.z = Math.max(1, viewArea.width / (canvas.width * b), viewArea.height / (canvas.height * b));
    view.x = viewArea.x + (viewArea.width - canvas.width * b * view.z) / 2;
    view.y = viewArea.y + (viewArea.height - canvas.height * b * view.z) / 2;
  }
  layout();
}
addEventListener('orientationchange', () => setTimeout(() => fitMode('fit'), 250));
screen.orientation?.addEventListener?.('change', () => setTimeout(() => fitMode('fit'), 250));

// ---------- full screen ----------
// Browsers that can (desktop, Android, iPad) get a button; iPhone Safari can't, and
// gets the whole screen from Add to Home Screen instead.
const fsElement = () => document.fullscreenElement || document.webkitFullscreenElement;
function toggleFullscreen() {
  const el = document.documentElement;
  if (fsElement()) (document.exitFullscreen || document.webkitExitFullscreen)?.call(document)?.catch?.(() => {});
  else (el.requestFullscreen || el.webkitRequestFullscreen)?.call(el)?.catch?.(() => {});
}
function markFullscreen() {
  const on = !!fsElement();
  // In full screen, Chrome and Edge let the page have the keys the browser keeps
  // (⌘W, ⌘T, Esc…), so those reach the Mac too; hold Esc to leave full screen.
  if (on) navigator.keyboard?.lock?.().catch(() => {});
  else navigator.keyboard?.unlock?.();
  $('#fsBtn').innerHTML = icon(on ? 'shrink' : 'expand');
  $('#fsBtn').setAttribute('aria-label', on ? 'Exit full screen' : 'Full screen');
}
if (document.fullscreenEnabled || document.webkitFullscreenEnabled) $('#fsBtn').classList.remove('hidden');
document.addEventListener('fullscreenchange', markFullscreen);
document.addEventListener('webkitfullscreenchange', markFullscreen);

// ---------- toolbar & panel ----------
// Done with this screen: stop the stream (and the extended display) before going.
function endViewing() {
  stopped = true;
  clearTimeout(rtcRetry);
  clearTimeout(g.longTimer);
  g.active = false;
  stopMomentum();
  kbd.blur();
  // Exit means done: remove the extended display now. A drop or closed tab instead
  // leaves it for the server's idle timeout, so a reconnect finds the windows in place.
  if (extActive() || secondScreen) send({ t: 'unextend' });
  sessionStorage.removeItem('lane');
  ws?.close(1000, 'Viewer exited');
  stopRTC(false);
  resetDecoder();
  wakeLock?.release().catch(() => {});
}

const actions = {
  exit: () => { endViewing(); location.assign(new URL('../', location.href).href); },
  // Ends the session and forgets this device, so the password is asked next time.
  signOut: async () => {
    endViewing();
    try { await fetch('/auth/logout', { method: 'POST' }); } catch {}
    location.assign('/login');
  },
  keyboard: toggleKeyboard,
  keySet: () => {
    settings.keySet = settings.keySet === 'code' ? 'edit' : 'code';
    store.set('keySet', settings.keySet);
    document.body.classList.toggle('keys-code', settings.keySet === 'code');
    $('#keySetBtn').setAttribute('aria-label', settings.keySet === 'code' ? 'Switch to editing keys' : 'Switch to keys for code and the terminal');
  },
  fullscreen: toggleFullscreen,
  more: () => openSheet($('#more').classList.contains('hidden')),
  close: () => { openSheet(false); openExtend(false); },
  mode: () => setMode(settings.mode === 'trackpad' ? 'touch' : 'trackpad'),
  typeText: () => send({ t: 'text', s: $('#clipText').value }),
  sendClip: () => { send({ t: 'clip-set', s: $('#clipText').value }); flash('Put on the Mac clipboard'); },
  pasteToMac: async () => {
    try {
      const text = await navigator.clipboard.readText();
      send({ t: 'clip-set', s: text });
      sendKey('v', ['cmd']);
      flash('Pasted on the Mac');
    } catch { flash('Clipboard access was blocked'); }
  },
  copyFromMac: () => {
    const text = new Promise((resolve) => { clipWaiter = resolve; send({ t: 'clip-get' }); setTimeout(() => resolve(macClip), 1500); });
    copyToPhone(text).then(() => flash('Copied from the Mac'), () => flash('Clipboard access was blocked'));
  },
  toastCopy: () => {
    copyToPhone(Promise.resolve(macClip)).then(() => flash('Copied'), () => flash('Clipboard access was blocked'));
  },
  toastClose: () => $('#toast').classList.add('hidden'),
  fit: () => fitMode('fit'),
  fillScreen: () => fitMode('fill'),
  busyTake: () => leaveBusy(true, false),
  busyWatch: () => watchInstead(),
  busyTakeClose: () => leaveBusy(true, true),
  busySecond: () => useAsSecondScreen(),
  busyNo: () => leaveBusy(false, false),
  extendPanel: () => openExtend(true),
  extendClose: () => openExtend(false),
  // Already on, but shown elsewhere (another tab or device): the main button shows it here,
  // and stopping it is the second button, so nobody turns it off by mistake.
  extendGo: () => (!extActive() ? startExtend() : extShown() ? stopExtend() : showExtend()),
  extendStop: () => stopExtend(),
  sendFile: () => $('#filePick').click(),
};

// ---------- extended display ----------
// Ask the Mac for a virtual second display the size of this screen, then show it. From a
// laptop or desktop browser it goes full screen, and the mouse then works like a monitor's.
// This device's own: "Extended display", or "Extended display 2" when another device has
// the first (vdisplay.go extSlotName). The Mac says which in its reply to extend.
let extName = store.get('extName', 'Extended display');
const extActive = () => displays.some((d) => d.name === extName);
const extShown = () => displays.some((d) => d.name === extName && d.id === shownDisplay);
let extBusy = false;

// From a 1.5x screen up the Mac makes it Retina: this screen's size in points, twice the
// pixels, so text is sharp and normal-sized. Below that, 1x at this screen's pixels. The
// Mac decides and bounds it (vdisplay.go extSizeFor); this mirrors it for the panel.
function extSpec() {
  const dpr = devicePixelRatio || 1, cw = screen.width, ch = screen.height;
  const retina = false;   // the Mac doesn't open Retina extended displays yet (retinaExtended in vdisplay.go)
  const f = retina ? Math.min(1, 1920 / cw, 1200 / ch) : dpr;
  return { cw, ch, dpr, retina, w: Math.round(cw * f) & ~1, h: Math.round(ch * f) & ~1, hz: settings.extHz };
}
let extGot = null;   // what the Mac last opened for this viewer: { w, h, retina }

function markExtend() {
  const on = extActive(), s = extSpec();
  // Once it's open, what it really is: macOS can start a Retina ask at 1x.
  const g = on && extGot ? extGot : s;
  $('#extSpec').textContent = `${g.w} × ${g.h}${g.retina ? ' · Retina' : ''} · ${s.hz} Hz`;
  $('#extState').textContent = extBusy ? (on ? 'Changing…' : 'Starting…') : on ? 'On' : 'Off';
  $('#extend').classList.toggle('on', on);
  $('#extendBtn').classList.toggle('live', on);
  const elsewhere = on && !extShown();
  $('#extGo').textContent = !on ? 'Start extended display' : elsewhere ? 'Show it on this screen' : 'Stop extended display';
  $('#extGo').disabled = extBusy;
  $('#extStop').classList.toggle('hidden', !elsewhere);
  $('#extStop').disabled = extBusy;
  $('#extNote').textContent = on
    ? 'It closes by itself 5 minutes after you leave this page.'
    : 'Only the screen is shared: no files and no commands.';
  document.querySelectorAll('[data-extfps]').forEach((b) => b.classList.toggle('on', +b.dataset.extfps === s.hz));
}

let pendingExt = 0;   // the extended display's ID, until the viewer has switched to it
function finishExtend(id, needListed = false) {
  if (pendingExt !== id) return;
  if (needListed && !displays.some((d) => d.id === id)) return;
  pendingExt = 0;
  chooseDisplay(id);
  openExtend(false);
}

function openExtend(open) {
  $('#extend').classList.toggle('hidden', !open);
  $('#backdrop').classList.toggle('hidden', !open);
  if (open) { $('#extErr').textContent = ''; kbd.blur(); markExtend(); }
}

function sendExtend() {
  const s = extSpec();
  extBusy = true;
  markExtend();
  // w x h (1x pixels) for a Mac on an older tailreach, which ignores cw, ch and dpr.
  send({ t: 'extend', cw: s.cw, ch: s.ch, dpr: s.dpr, w: Math.round(s.cw * s.dpr), h: Math.round(s.ch * s.dpr), hz: s.hz });
}

function startExtend() {
  $('#extErr').textContent = '';
  sendExtend();
  document.documentElement.requestFullscreen?.().catch(() => {});   // needs this tap
}

function showExtend() {
  const d = displays.find((x) => x.name === extName);
  if (!d) return;
  chooseDisplay(d.id);
  openExtend(false);
  document.documentElement.requestFullscreen?.().catch(() => {});   // needs this tap
}

function stopExtend() {
  extBusy = true;
  markExtend();
  send({ t: 'unextend' });
}

document.addEventListener('click', (e) => {
  const b = e.target.closest('[data-extfps]');
  if (!b || +b.dataset.extfps === extSpec().hz) return;
  settings.extHz = +b.dataset.extfps;
  store.set('extHz', settings.extHz);
  if (extActive()) sendExtend();   // the same display, streamed at the new rate
  else markExtend();
});

function setMode(m) {
  settings.mode = m;
  store.set('mode', m);
  document.body.dataset.mode = m;
  $('#modeBtn').innerHTML = icon(m === 'trackpad' ? 'trackpad' : 'touch');
  markSegments();
}

function openSheet(open) {
  $('#more').classList.toggle('hidden', !open);
  $('#backdrop').classList.toggle('hidden', !open);
  document.body.classList.toggle('sheet-open', open);
  if (open) kbd.blur();
  else resetPageZoom();
}

document.addEventListener('click', (e) => {
  const b = e.target.closest('button, [data-act]');
  if (!b) return;
  const d = b.dataset;
  if ('close' in d && b.closest('#more')) openSheet(false);
  if (d.act) actions[d.act]?.();
  if (d.key) sendKey(d.key);
  if (d.text) sendText(d.text);
  if (d.media) send({ t: 'media', k: d.media });
  if (d.combo) {
    const parts = d.combo.split('+');
    const k = parts.pop();
    sendKey(k, parts);
  }
  if (d.mod) {
    sticky.has(d.mod) ? sticky.delete(d.mod) : sticky.add(d.mod);
    b.classList.toggle('active', sticky.has(d.mod));
  }
});
// Toolbar taps shouldn't close the on-screen keyboard
document.querySelectorAll('#bar button, #keys button').forEach((b) => b.addEventListener('mousedown', (e) => e.preventDefault()));
document.querySelectorAll('#bar button, #keys button').forEach((b) => b.addEventListener('touchstart', () => {}, { passive: true }));
$('#status').addEventListener('click', () => document.body.classList.toggle('bar-hidden'));   // the bar's observer re-fits

// The grip moves the toolbar anywhere on the screen (it stays there next time), and a tap
// on it folds the toolbar down to just the grip, or opens it again.
const grip = $('#grip');
let gripFrom = null;   // where the drag started: the pointer, and the bar's centre
grip.addEventListener('pointerdown', (e) => {
  e.preventDefault();
  grip.setPointerCapture(e.pointerId);
  const r = $('#bar').getBoundingClientRect();
  gripFrom = { px: e.clientX, py: e.clientY, cx: r.left + r.width / 2, cy: r.top + r.height / 2, moved: false };
});
grip.addEventListener('pointermove', (e) => {
  if (!gripFrom || !grip.hasPointerCapture(e.pointerId)) return;
  const dx = e.clientX - gripFrom.px, dy = e.clientY - gripFrom.py;
  if (!gripFrom.moved && Math.hypot(dx, dy) < 6) return;
  gripFrom.moved = true;
  document.body.classList.add('dragging-bar');
  settings.barAt = { x: (gripFrom.cx + dx) / innerWidth, y: (gripFrom.cy + dy) / innerHeight };
  placeBar();
});
const dropBar = (e) => {
  if (!gripFrom) return;
  const tap = !gripFrom.moved && e.type === 'pointerup';
  gripFrom = null;
  document.body.classList.remove('dragging-bar');
  if (tap) {
    settings.barMini = !settings.barMini;
    document.body.classList.toggle('bar-mini', settings.barMini);
    store.set('barMini', settings.barMini);
  } else {
    store.set('barAt', settings.barAt);
  }
  placeBar();
};
grip.addEventListener('pointerup', dropBar);
grip.addEventListener('pointercancel', dropBar);

// Settings
// Segmented controls: <button data-set="quality" data-value="auto">
function markSegments() {
  document.querySelectorAll('[data-set]').forEach((b) =>
    b.classList.toggle('on', String(settings[b.dataset.set]) === b.dataset.value));
}
document.addEventListener('click', (e) => {
  const d = e.target.closest('[data-display]');
  if (d && +d.dataset.display !== shownDisplay) chooseDisplay(+d.dataset.display);
});
document.addEventListener('click', (e) => {
  const b = e.target.closest('[data-set]');
  if (!b) return;
  const key = b.dataset.set, v = b.dataset.value;
  if (key === 'mode') return setMode(v);
  if (String(settings[key]) === v) return;
  settings[key] = key === 'fps' ? +v : v;
  store.set(key, settings[key]);
  markSegments();
  if (key === 'codec') return location.reload();   // a fresh start with the other codec
  ws?.close();   // reconnect with the new stream settings
});
$('#speed').value = settings.speed;
$('#natural').checked = settings.natural;
$('#clipSync').checked = settings.clipSync;
$('#clipSync').addEventListener('change', (e) => { settings.clipSync = e.target.checked; store.set('clipSync', settings.clipSync); });
$('#speed').addEventListener('input', (e) => { settings.speed = +e.target.value; store.set('speed', settings.speed); });
$('#natural').addEventListener('change', (e) => { settings.natural = e.target.checked; store.set('natural', settings.natural); });
$('#direct').checked = settings.direct;
$('#direct').addEventListener('change', (e) => { store.set('direct', e.target.checked); location.reload(); });
markDirect();
$('#sound').checked = settings.audio;
$('#sound').addEventListener('change', (e) => {
  settings.audio = e.target.checked;
  store.set('audio', settings.audio);
  if (settings.audio) sound.play().catch(() => {});   // inside this tap, so the browser allows sound later
  else sound.srcObject = null;
  ws?.close();   // reconnect with sound on or off
});

setMode(settings.mode);
boot();
