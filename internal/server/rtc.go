package server

import (
	crand "crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TanmayDoesAI/tailreach/internal/ratectl"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// WebRTC video: the same hardware H.264, but carried the way AirPlay and FaceTime carry
// video. UDP (a lost packet is resent or skipped, never stalls everything behind it),
// a jitter buffer on the phone, and Google Congestion Control steering the encoder.
//
// Input rides the same connection, on two data channels the browser opens:
//   "input": ordered and reliable (clicks, keys, scrolls, trackpad moves)
//   "move":  unordered, never resent (pointer positions, and the Mac's cursor reports
//            back): a lost one is simply replaced by the next, so nothing ever waits.
// Over UDP, a lost packet holds up nothing else, unlike the WebSocket's TCP.
//
// ICE only ever offers this node's Tailscale address, so media and input flow over the
// tailnet and nowhere else. The WebSocket stays up for control, and carries video and
// input too if WebRTC can't connect.

const rtcPort = "50050"

var rtcMux struct {
	sync.Mutex
	mux ice.UDPMux
}

// iceMux is one UDP socket on our tailnet IP, shared by every peer connection.
func (a *app) iceMux() (ice.UDPMux, error) {
	rtcMux.Lock()
	defer rtcMux.Unlock()
	if rtcMux.mux != nil {
		return rtcMux.mux, nil
	}
	if a.tsIP4 == "" {
		return nil, errors.New("no tailnet IPv4 address")
	}
	pc, err := a.srv.ListenPacket("udp", net.JoinHostPort(a.tsIP4, rtcPort))
	if err != nil {
		return nil, err
	}
	rtcMux.mux = webrtc.NewICEUDPMux(nil, pc)
	return rtcMux.mux, nil
}

type rtcSession struct {
	pc        *webrtc.PeerConnection
	track     *webrtc.TrackLocalStaticRTP
	sound     *webrtc.TrackLocalStaticSample // the Mac's sound, only if the viewer turned it on
	connected atomic.Bool
	sentBytes atomic.Int64
	sentTotal atomic.Int64 // never reset: the rate controller reads its own deltas
	move      atomic.Pointer[webrtc.DataChannel]
	tiles     atomic.Pointer[webrtc.DataChannel] // lossless still tiles (tiles.go), if the viewer opened it
	done      chan struct{}

	rateBps atomic.Int64 // encoder target, for the retransmit budget (nacklimit.go)
	baseRTT atomic.Int64 // the path's lowest recent probe round trip, ms (0 = none yet)
	rrLoss  atomic.Int64 // per-mille lost, from the viewer's receiver reports
	rrAt    atomic.Int64 // unix ms of the last report

	probeMu   sync.Mutex
	floor     ratectl.RTTFloor // probe round trips → standing queue (ratectl.go)
	lastPong  time.Time        // zero until the first reply
	twccFloor ratectl.RTTFloor // transport-cc one-way delays → standing queue (twcc.go)
	lastTWCC  time.Time

	twccMu   sync.Mutex
	twccSent [4096]twccSend // send time by transport-wide sequence number
	twccBase int64          // first one-way delay seen, so readings stay positive
	urgent   chan struct{}  // the transport-cc queue just jumped: run the rate controller now

	mu        sync.Mutex
	hevc      bool
	params    [][]byte // SPS/PPS (and HEVC's VPS), sent in front of every keyframe
	pkt       rtp.Packetizer
	basePTS   uint64 // µs of the first frame
	baseRTP   uint32
	lastRTP   uint32
	started   bool
	lastKF    time.Time
	lastFix   time.Time // last loss repair the viewer asked for (lost)
	kfBytes   int       // size of the last keyframe: how long the next one will take to send
	keySent   time.Time // when the connection's first keyframe went out (zero: not yet)
	prodAt    time.Time // start of the current produced-rate window
	prodBytes int64     // bytes the encoder produced in it

	frameNo uint32    // frames sent, for the tag each carries (frametag.go)
	refNo   uint32    // ...and how many of them other frames refer to
	info    frameInfo // what the helper said about the next frame (type 5)
	ltr     [256]ltrFrame
	ltrAt   int
	noRef   [4096]seqMark // recent packets, by sequence number: was their frame one nothing refers to?
	ltrOn   atomic.Bool   // the viewer repairs losses itself (direct video + LTR): keyframe requests from its <video> are ignored

	sendq      chan pacedFrame // frames waiting for the pacer (sendLoop)
	twccLogged int             // debug: feedback messages logged so far
	prodBps    atomic.Int64    // what the encoder actually produced lately, bit/s (paceBps)
	backlog    atomic.Int64    // bytes queued for the pacer and not yet sent
}

// Keyframes are expensive; heavy loss can ask for one per packet. One per this long is the
// least, and more apart on a slow link: see keyframeDue.
const keyframeEvery = 300 * time.Millisecond

// A viewer's loss repairs (LTR refreshes): at most one this often.
const refreshEvery = 100 * time.Millisecond

// Pacing: each frame's packets leave at paceFactor times the encoder's rate (never under
// paceMin), after a first paceBurst bytes that go at once. A typical frame fits in the burst
// and leaves as soon as it is encoded; a keyframe, or a big frame on a slow link, is spread
// out instead of hitting the radio's buffer (5G) or the bottleneck as one burst, where its
// tail and the packets behind it would be dropped.
//
// A connection's first keyframe goes out unpaced: nothing else is in flight then, and it is
// what the viewer is waiting to see.
//
// Nor is the pace ever much under what the encoder really produces (prodFactor). Pacing
// spreads a burst over a frame or two; it mustn't hold the stream below its own output.
// At the start the encoder makes far more than its target (a 3 Mbit/s target made ~15
// Mbit/s for the first second, as on main), and paced at the 12 Mbit/s floor every frame
// of that second queued behind the last: 150-230 ms late (streambench S0, on a Mac).
// On a congested path the output follows the target anyway, so this changes nothing there.
// Until the first reading (prodWindow) the pace is at least paceStart: measured, the first
// 80 ms of a connection held a second keyframe and 40-55 KB frames at 60 fps, and paced at
// the 12 Mbit/s floor they queued up to 176 ms. Main sends all of it unpaced.
const (
	paceFactor = 2.5
	paceMin    = 12_000_000 // bit/s: a keyframe at a low rate still arrives within a few hundred ms
	paceBurst  = 10 * 1200  // bytes: ten full packets
	prodFactor = 1.25
	prodWindow = 250 * time.Millisecond
	paceStart  = 40_000_000 // bit/s, until the encoder's output has been measured

	startKeysUnpaced = time.Second
)

// frameInfo is the helper's note on a frame (type 5): its LTR token and flags.
type frameInfo struct {
	token uint64
	flags byte
	ok    bool
	tiles []byte // cells changed since the last frame (still tiles on), see tilesTag
}

// ltrFrame maps a sent frame's RTP timestamp to its LTR token, for the viewer's acks.
type ltrFrame struct {
	ts    uint32
	token uint64
}

type seqMark struct {
	seq   uint16
	set   bool
	noRef bool
}

// droppable says a lost packet needn't be resent: nothing refers to its frame, and the
// viewer's direct video copes with a gap of such frames (its hidden <video> would ask for a
// keyframe, so not while that is what recovers losses).
func (s *rtcSession) droppable(seq uint16) bool {
	if !s.ltrOn.Load() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.noRef[seq%uint16(len(s.noRef))]
	return m.set && m.seq == seq && m.noRef
}

type pacedFrame struct {
	pkts    []*rtp.Packet
	unpaced bool
	at      time.Time // when it was queued (debug: the connection's first seconds are logged)
	key     bool
}

// newRTC answers the browser's offer, with HEVC video if hevc (the viewer asked for it,
// having checked it can decode it), else H.264, and Opus sound if sound. onKeyframe is
// called when the browser asks for one; onInput for each command arriving on a data
// channel, with a way to answer on it.
//
// lanIP is "" for a tailnet viewer (media on our tailnet address), or for Wi-Fi mode
// (lan.go) the Mac's LAN address the viewer reached.
func (a *app) newRTC(lanIP, offer string, hevc, sound bool, onKeyframe, onConnected, onFailed func(),
	onInput func(msg []byte, reply func([]byte))) (*rtcSession, string, error) {
	mux, err := a.iceMux()
	if lanIP != "" {
		mux, err = lanICEMux(lanIP)
	}
	if err != nil {
		return nil, "", err
	}

	m := &webrtc.MediaEngine{}
	feedback := []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"}, {Type: webrtc.TypeRTCPFBTransportCC}}
	mime := webrtc.MimeTypeH264
	fmtps := map[webrtc.PayloadType]string{
		102: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640c1f",
		106: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
	}
	if hevc {
		mime = webrtc.MimeTypeH265
		fmtps = map[webrtc.PayloadType]string{116: "level-id=180;profile-id=1;tier-flag=0;tx-mode=SRST"}
	}
	for pt, fmtp := range fmtps {
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: mime, ClockRate: 90000, RTCPFeedback: feedback, SDPFmtpLine: fmtp},
			PayloadType:        pt,
		}, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, "", err
		}
	}

	opus := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1;stereo=1"}
	if sound {
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: opus, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
			return nil, "", err
		}
	}

	s := &rtcSession{done: make(chan struct{}), hevc: hevc, urgent: make(chan struct{}, 1)}
	// Only what the stream uses: NACK retransmits (trimmed by nackLimiter) and RTCP reports,
	// whose loss figure feeds the rate controller. No congestion-control interceptor (GCC):
	// Controller reads the queue directly. Transport-cc feedback is negotiated, but only its
	// arrival times are used, as a second queue reading (twcc.go).
	// Pacing is our own (sendLoop): pion's pacer only comes with its congestion control.
	reg := &interceptor.Registry{}
	reg.Add(twccRecorderFactory{s})                                                                     // innermost of the senders: sees the transport-cc numbers added below
	reg.Add(ratectl.NackLimiterFactory{RateBps: &s.rateBps, RTTMs: &s.baseRTT, Droppable: s.droppable}) // ahead of the NACK responder: trims its work
	if err := webrtc.ConfigureNack(m, reg); err != nil {
		return nil, "", err
	}
	if err := webrtc.ConfigureRTCPReports(reg); err != nil {
		return nil, "", err
	}
	if err := webrtc.ConfigureTWCCHeaderExtensionSender(m, reg); err != nil { // numbers for transport-cc (twcc.go)
		return nil, "", err
	}

	se := webrtc.SettingEngine{}
	se.SetICEUDPMux(mux)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)

	api := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(reg), webrtc.WithSettingEngine(se))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, "", err
	}
	s.pc = pc
	s.track, err = webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: mime, ClockRate: 90000}, "screen", "tailreach")
	if err != nil {
		pc.Close()
		return nil, "", err
	}
	sender, err := pc.AddTrack(s.track)
	if err != nil {
		pc.Close()
		return nil, "", err
	}
	if sound {
		if s.sound, err = webrtc.NewTrackLocalStaticSample(opus, "sound", "tailreach"); err == nil {
			_, err = pc.AddTrack(s.sound)
		}
		if err != nil {
			pc.Close()
			return nil, "", err
		}
	}
	// SSRC and payload type are filled in per connection by the track.
	var payloader rtp.Payloader = &codecs.H264Payloader{}
	if hevc {
		payloader = &codecs.H265Payloader{}
	}
	s.pkt = rtp.NewPacketizer(1200, 0, 0, payloader, rtp.NewRandomSequencer(), 90000)
	s.baseRTP = randUint32()
	s.sendq = make(chan pacedFrame, 256)
	go s.sendLoop()
	go func() { // keyframe requests from the browser (decoder reset, heavy loss)
		for {
			pkts, _, err := sender.ReadRTCP()
			if err != nil {
				return
			}
			for _, p := range pkts {
				if fb, ok := p.(*rtcp.TransportLayerCC); ok {
					if s.onTWCC(fb) {
						select {
						case s.urgent <- struct{}{}:
						default:
						}
					}
					continue
				}
				if rr, ok := p.(*rtcp.ReceiverReport); ok {
					for _, rep := range rr.Reports {
						s.rrLoss.Store(int64(rep.FractionLost) * 1000 / 256)
						s.rrAt.Store(time.Now().UnixMilli())
					}
					continue
				}
				switch p.(type) {
				case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
					if s.ltrOn.Load() {
						dlog("keyframe request from the viewer's <video> ignored: it repairs losses itself (LTR)")
						continue
					}
					due := s.keyframeDue()
					dlog("keyframe request from the viewer (%T), sent: %v", p, due)
					if due {
						onKeyframe()
					}
				}
			}
		}
	}()
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		label := dc.Label()
		if label != "input" && label != "move" && label != "tiles" {
			dc.Close()
			return
		}
		dc.OnOpen(func() {
			dlog("data channel %q open", label)
			if label == "move" {
				s.move.Store(dc)
				go s.probeLoop()
			}
			if label == "tiles" {
				s.tiles.Store(dc)
			}
		})
		if label == "tiles" {
			return // Mac → viewer only: nothing it sends is read
		}
		dc.OnMessage(func(m webrtc.DataChannelMessage) {
			if m.IsString {
				onInput(m.Data, func(b []byte) { dc.SendText(string(b)) })
			}
		})
	})
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		dlog("webrtc %s", st)
		if debugLog && st == webrtc.PeerConnectionStateConnected {
			if t := pc.SCTP().Transport().ICETransport(); t != nil {
				if pair, err := t.GetSelectedCandidatePair(); err == nil && pair != nil {
					dlog("webrtc path: %s:%d (%s) ↔ %s:%d (%s)", pair.Local.Address, pair.Local.Port, pair.Local.Typ,
						pair.Remote.Address, pair.Remote.Port, pair.Remote.Typ)
				}
			}
		}
		switch st {
		case webrtc.PeerConnectionStateConnected:
			if !s.connected.Swap(true) {
				onConnected()
			}
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			if s.connected.Swap(false) {
				onFailed()
			}
		}
	})

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		pc.Close()
		return nil, "", err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		pc.Close()
		return nil, "", err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		pc.Close()
		return nil, "", err
	}
	select {
	case <-gathered:
	case <-time.After(3 * time.Second):
	}
	return s, pc.LocalDescription().SDP, nil
}

// setConfig takes the helper's decoder config message ([1][u16 len][json][avcC or hvcC])
// and keeps its parameter sets.
func (s *rtcSession) setConfig(msg []byte) {
	if len(msg) < 3 {
		return
	}
	jl := int(binary.BigEndian.Uint16(msg[1:3]))
	if len(msg) < 3+jl {
		return
	}
	var params [][]byte
	if s.hevc {
		params = parseHvcC(msg[3+jl:])
	} else {
		sps, pps := parseAvcC(msg[3+jl:])
		params = append(sps, pps...)
	}
	s.mu.Lock()
	s.params = params
	s.mu.Unlock()
}

// writeFrame takes a helper video message ([2][u8 key][u64 µs][AVCC NALs]) and sends it.
// Each frame's RTP timestamp is its own capture time, so the browser's jitter buffer
// sees true timing, including long still stretches between bursts of movement.
func (s *rtcSession) writeFrame(msg []byte) error {
	if len(msg) < 10 {
		return nil
	}
	key := msg[1] == 1
	pts := binary.BigEndian.Uint64(msg[2:10])
	s.mu.Lock()
	if !s.started {
		s.started, s.basePTS = true, pts
	}
	// The frame the viewer can start from, and any other keyframe in the first second (a
	// warm capture sends a fresh one, and the new connection asks for another 20-30 ms later).
	first := key && (s.keySent.IsZero() || time.Since(s.keySent) < startKeysUnpaced)
	if key && s.keySent.IsZero() {
		s.keySent = time.Now()
	}
	ts := s.baseRTP + uint32((pts-s.basePTS)*90/1000) // wraps naturally
	if pts < s.basePTS || (ts-s.lastRTP > 1<<31 && s.lastRTP != 0) {
		ts = s.lastRTP + 1 // never step backwards
	}
	s.lastRTP = ts
	var annexB []byte
	if key { // decoders need the parameter sets in front of every keyframe
		s.lastKF = time.Now()
		for _, n := range s.params {
			annexB = append(append(annexB, 0, 0, 0, 1), n...)
		}
	}
	info := s.info
	s.info = frameInfo{}
	var flags byte
	if info.ok {
		flags = info.flags & (tagAck | tagRefresh | tagNoRef)
		if flags&tagAck != 0 {
			s.ltr[s.ltrAt%len(s.ltr)] = ltrFrame{ts, info.token}
			s.ltrAt++
		}
	}
	s.frameNo++
	if key || flags&tagNoRef == 0 {
		s.refNo++
	}
	var tid1 byte = 1
	if s.hevc {
		tid1 = hevcTid1(msg[10:])
	}
	if len(info.tiles) > 0 {
		annexB = append(append(annexB, 0, 0, 0, 1), tilesTag(s.hevc, tid1, info.tiles)...)
	}
	annexB = append(append(annexB, 0, 0, 0, 1), frameTag(s.hevc, tid1, s.frameNo, s.refNo, flags)...)
	annexB = appendAnnexB(annexB, msg[10:])
	if key {
		s.kfBytes = len(annexB)
	}
	pkts := s.pkt.Packetize(annexB, 0)
	s.sentBytes.Add(int64(len(annexB)))
	s.sentTotal.Add(int64(len(annexB)))
	size := 0
	noRef := flags&tagNoRef != 0 && !key
	for _, p := range pkts {
		p.Timestamp = ts
		size += len(p.Payload)
		s.noRef[p.SequenceNumber%uint16(len(s.noRef))] = seqMark{p.SequenceNumber, true, noRef}
	}
	s.noteProduced(int64(size), time.Now())
	s.mu.Unlock()
	s.backlog.Add(int64(size))
	select {
	case s.sendq <- pacedFrame{pkts, first, time.Now(), key}:
	case <-s.done:
	}
	return nil
}

// setInfo keeps the helper's note on the frame that follows it ([5][u64 token][u8 flags],
// then with still tiles on the cells it changed: [u32 capture number][u8 cols][u8 rows][bits]).
func (s *rtcSession) setInfo(msg []byte) {
	if len(msg) < 10 {
		return
	}
	info := frameInfo{token: binary.BigEndian.Uint64(msg[1:9]), flags: msg[9], ok: true}
	if note := msg[10:]; validTileNote(note) {
		info.tiles = append([]byte(nil), note...)
	}
	s.mu.Lock()
	s.info = info
	s.mu.Unlock()
}

// ltrToken is the LTR token of the frame sent with this RTP timestamp, if it had one.
func (s *rtcSession) ltrToken(ts uint32) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.ltr {
		if f.ts == ts && f.token != 0 {
			return f.token, true
		}
	}
	return 0, false
}

// refreshDue rate-limits loss repairs asked for by the viewer: an LTR refresh is small, but
// a viewer that keeps losing frames shouldn't get one per frame.
func (s *rtcSession) refreshDue() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.lastFix) < refreshEvery {
		return false
	}
	s.lastFix = time.Now()
	return true
}

// keyframeDue says whether a keyframe asked for now (lost packets, a decoder reset) should be
// made, and if so counts it as made. Not within keyframeEvery of the last one, nor within
// twice the time the last one took to send at the current rate: on a slow link a keyframe
// takes most of a second to get through, and asking for the next one before it has (its own
// packets arriving late read as loss) only piles keyframes up behind each other.
func (s *rtcSession) keyframeDue() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	gap := keyframeEvery
	if r := s.rateBps.Load(); r > 0 {
		gap = max(gap, time.Duration(int64(s.kfBytes)*8*2*int64(time.Second)/r))
	}
	if time.Since(s.lastKF) < gap {
		return false
	}
	s.lastKF = time.Now()
	return true
}

// sendLoop sends the frames writeFrame queues, paced (see paceFactor). Frames are never
// dropped here: each one is a reference for the next.
func (s *rtcSession) sendLoop() {
	noPace := debugOff("pace")
	var tokens float64 = paceBurst // bytes that may go now
	last := time.Now()
	var began time.Time // first frame: its first seconds are logged (debug builds)
	for {
		var f pacedFrame
		select {
		case <-s.done:
			return
		case f = <-s.sendq:
		}
		for _, p := range f.pkts {
			n := float64(len(p.Payload) + 12)
			for !f.unpaced && !noPace {
				now := time.Now()
				rate := s.paceBps() / 8 // bytes/s
				tokens = min(paceBurst, tokens+now.Sub(last).Seconds()*rate)
				last = now
				if tokens >= n || tokens >= paceBurst {
					break
				}
				time.Sleep(time.Duration((n - tokens) / rate * float64(time.Second)))
			}
			tokens -= n
			s.backlog.Add(-int64(len(p.Payload)))
			if err := s.track.WriteRTP(p); err != nil {
				dlog("webrtc write: %v", err)
			}
		}
		if debugLog && !f.at.IsZero() {
			if began.IsZero() {
				began = f.at
			}
			if f.at.Sub(began) < 3*time.Second {
				size := 0
				for _, p := range f.pkts {
					size += len(p.Payload)
				}
				dlog("pace +%dms: %d KB key=%v unpaced=%v left after %d ms, pace %.0f Mbit/s, encoder target %d kbit/s",
					f.at.Sub(began).Milliseconds(), size>>10, f.key, f.unpaced, time.Since(f.at).Milliseconds(), s.paceBps()/1e6, s.rateBps.Load()/1000)
			}
		}
	}
}

func (s *rtcSession) paceBps() float64 {
	prod := float64(s.prodBps.Load())
	if prod == 0 {
		prod = paceStart / prodFactor
	}
	return max(paceMin, paceFactor*float64(s.rateBps.Load()), prodFactor*prod)
}

// noteProduced counts what the encoder handed over, for paceBps. Called with s.mu held.
func (s *rtcSession) noteProduced(bytes int64, now time.Time) {
	if s.prodAt.IsZero() {
		s.prodAt = now
	}
	s.prodBytes += bytes
	if el := now.Sub(s.prodAt); el >= prodWindow {
		s.prodBps.Store(int64(float64(s.prodBytes*8) / el.Seconds()))
		s.prodAt, s.prodBytes = now, 0
	}
}

// paceBacklogMs is how long what's waiting for the pacer will take to go out.
func (s *rtcSession) paceBacklogMs() int64 {
	return int64(float64(s.backlog.Load()*8*1000) / s.paceBps())
}

// writeAudio takes a helper audio message ([4][u64 µs][Opus packet], 20 ms) and sends it.
func (s *rtcSession) writeAudio(msg []byte) {
	if s.sound == nil || len(msg) < 10 {
		return
	}
	s.sound.WriteSample(media.Sample{Data: msg[9:], Duration: 20 * time.Millisecond})
	s.sentBytes.Add(int64(len(msg) - 9))
}

// sendMove sends a message the newest copy of which is all that matters (a cursor report)
// on the unreliable channel. False if that channel isn't open.
func (s *rtcSession) sendMove(msg []byte) bool {
	dc := s.move.Load()
	if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen {
		return false
	}
	if dc.BufferedAmount() < 32<<10 { // backed up: skip this one, a newer report follows
		dc.SendText(string(msg))
	}
	return true
}

func randUint32() uint32 {
	var b [4]byte
	crand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])
}

func (s *rtcSession) close() {
	s.probeMu.Lock()
	select {
	case <-s.done:
	default:
		close(s.done)
	}
	s.probeMu.Unlock()
	s.pc.Close()
}

// probeLoop pings the viewer four times a second on the unordered channel. The reply
// comes back behind whatever video is queued on the path, so its round trip minus the
// best recent one is the standing queue: the rate controller's main signal. Unordered
// and never resent, so a lost ping is just a missed sample, never a stale one.
func (s *rtcSession) probeLoop() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		if dc := s.move.Load(); dc != nil && dc.ReadyState() == webrtc.DataChannelStateOpen {
			dc.SendText(string(jsonMsg(map[string]any{"t": "sping", "at": time.Now().UnixMilli()})))
		}
	}
}

// pong takes the viewer's reply to a probe.
func (s *rtcSession) pong(at float64) {
	now := time.Now()
	rtt := now.UnixMilli() - int64(at)
	if rtt < 0 || rtt > 30_000 {
		return
	}
	s.probeMu.Lock()
	s.floor.Add(now, rtt)
	s.baseRTT.Store(s.floor.Base(now))
	s.lastPong = now
	s.probeMu.Unlock()
}

// queueMs is the standing queue on the path in ms; -1 before the first probe reply.
// Replies that stop altogether (a 5G blackout) read as a deep queue: nothing is
// getting through, so nothing more should be pushed at it.
func (s *rtcSession) queueMs() int64 {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if s.lastPong.IsZero() {
		return -1
	}
	if time.Since(s.lastPong) > 1500*time.Millisecond {
		return ratectl.QueueSevere + 1
	}
	q := s.floor.Queue(time.Now())
	if time.Since(s.lastTWCC) < time.Second && !debugOff("twcc") {
		q = max(q, s.twccFloor.Queue(time.Now())) // the fresher, per-packet reading, when the browser sends it
	}
	return q
}

// newLoss is the packet loss in the viewer's latest receiver report (0..1), once per
// report (about a second apart): reading one report on every tick would cut for the
// same loss four times. Not GCC's transport-feedback loss: that counts every packet
// still in flight or reordered when feedback is sent, 5-30% on a clean 5G path.
func (s *rtcSession) newLoss(seen *int64) float64 {
	at := s.rrAt.Load()
	if at == *seen {
		return 0
	}
	*seen = at
	return float64(s.rrLoss.Load()) / 1000
}

// appendAnnexB converts 4-byte length-prefixed NAL units to start-code-prefixed ones.
func appendAnnexB(dst, avcc []byte) []byte {
	for len(avcc) >= 4 {
		n := int(binary.BigEndian.Uint32(avcc[:4]))
		avcc = avcc[4:]
		if n > len(avcc) {
			break
		}
		dst = append(append(dst, 0, 0, 0, 1), avcc[:n]...)
		avcc = avcc[n:]
	}
	return dst
}

// parseAvcC pulls the SPS and PPS out of an AVCDecoderConfigurationRecord.
func parseAvcC(b []byte) (sps, pps [][]byte) {
	if len(b) < 7 {
		return
	}
	i := 5
	nSPS := int(b[i] & 0x1f)
	i++
	for k := 0; k < nSPS && i+2 <= len(b); k++ {
		n := int(binary.BigEndian.Uint16(b[i:]))
		i += 2
		if i+n > len(b) {
			return
		}
		sps = append(sps, append([]byte(nil), b[i:i+n]...))
		i += n
	}
	if i >= len(b) {
		return
	}
	nPPS := int(b[i])
	i++
	for k := 0; k < nPPS && i+2 <= len(b); k++ {
		n := int(binary.BigEndian.Uint16(b[i:]))
		i += 2
		if i+n > len(b) {
			return
		}
		pps = append(pps, append([]byte(nil), b[i:i+n]...))
		i += n
	}
	return
}

// parseHvcC pulls the VPS, SPS and PPS out of an HEVCDecoderConfigurationRecord.
func parseHvcC(b []byte) (params [][]byte) {
	if len(b) < 23 {
		return nil
	}
	i, arrays := 23, int(b[22])
	for k := 0; k < arrays && i+3 <= len(b); k++ {
		n := int(binary.BigEndian.Uint16(b[i+1:]))
		i += 3
		for j := 0; j < n && i+2 <= len(b); j++ {
			l := int(binary.BigEndian.Uint16(b[i:]))
			i += 2
			if i+l > len(b) {
				return params
			}
			params = append(params, append([]byte(nil), b[i:i+l]...))
			i += l
		}
	}
	return params
}

func jsonMsg(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
