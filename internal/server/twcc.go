package server

import (
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
)

// Transport-wide feedback (transport-cc) as a second queue signal. The browser reports when
// each video packet arrived, every 50-100 ms; with our own send times that is the one-way
// delay of every packet, so a queue building on the path shows within one feedback interval
// instead of at the next 250 ms probe. Only the delay is used: pion's congestion control
// (GCC) stays out, for the reasons in ratectl.go.
//
// Each feedback message gives one sample: the smallest one-way delay among its packets (what
// even the luckiest packet waited, so the standing queue and not the burst a frame's own
// packets make). An RTTFloor turns samples into a queue reading, as for the probe. The clocks
// at the two ends differ by a constant, which the floor subtracts away.

type twccSend struct {
	seq uint16
	at  time.Time
	set bool
}

// twccRecorderFactory notes when each packet carrying a transport-wide sequence number is
// sent. Registered before the interceptor that adds the numbers, so it sees them.
type twccRecorderFactory struct{ s *rtcSession }

func (f twccRecorderFactory) NewInterceptor(string) (interceptor.Interceptor, error) {
	return &twccRecorder{s: f.s}, nil
}

type twccRecorder struct {
	interceptor.NoOp
	s *rtcSession
}

func (r *twccRecorder) BindLocalStream(info *interceptor.StreamInfo, w interceptor.RTPWriter) interceptor.RTPWriter {
	id := 0
	for _, e := range info.RTPHeaderExtensions {
		if e.URI == sdp.TransportCCURI {
			id = e.ID
		}
	}
	if id == 0 {
		return w
	}
	return interceptor.RTPWriterFunc(func(h *rtp.Header, payload []byte, a interceptor.Attributes) (int, error) {
		if ext := h.GetExtension(uint8(id)); len(ext) >= 2 {
			seq := uint16(ext[0])<<8 | uint16(ext[1])
			r.s.twccMu.Lock()
			// A resend carries its packet's number again: keep the first send time. With the
			// resend's (a round trip later) a copy that did arrive, late or reordered, read
			// a round trip too fast; that sample set the floor, and every honest one after it
			// read as a queue (measured: 257 ms at a 250 ms round trip, rate stuck at 500 kbit/s).
			if old := &r.s.twccSent[seq%uint16(len(r.s.twccSent))]; !(old.set && old.seq == seq && time.Since(old.at) < twccResendKeep) {
				*old = twccSend{seq, time.Now(), true}
			}
			r.s.twccMu.Unlock()
		}
		return w.Write(h, payload, a)
	})
}

type twccArrival struct {
	seq uint16
	us  int64 // arrival, µs on the receiver's clock
}

// twccArrivals lists the packets a feedback message says arrived, with their arrival times.
func twccArrivals(fb *rtcp.TransportLayerCC) []twccArrival {
	var out []twccArrival
	at := int64(fb.ReferenceTime) * 64_000 // µs
	seq, d := fb.BaseSequenceNumber, 0
	left := int(fb.PacketStatusCount)
	status := func(sym uint16) {
		if left <= 0 {
			return
		}
		left--
		if (sym == rtcp.TypeTCCPacketReceivedSmallDelta || sym == rtcp.TypeTCCPacketReceivedLargeDelta) && d < len(fb.RecvDeltas) {
			at += fb.RecvDeltas[d].Delta
			d++
			out = append(out, twccArrival{seq, at})
		}
		seq++
	}
	for _, c := range fb.PacketChunks {
		switch c := c.(type) {
		case *rtcp.RunLengthChunk:
			for i := 0; i < int(c.RunLength); i++ {
				status(c.PacketStatusSymbol)
			}
		case *rtcp.StatusVectorChunk:
			for _, sym := range c.SymbolList {
				if c.SymbolSize == rtcp.TypeTCCSymbolSizeOneBit && sym == 1 {
					sym = rtcp.TypeTCCPacketReceivedSmallDelta
				}
				status(sym)
			}
		}
	}
	return out
}

// onTWCC takes one feedback message. It returns true when the queue it shows jumped by more
// than the rate controller's threshold for a sudden drop: worth acting on now.
func (s *rtcSession) onTWCC(fb *rtcp.TransportLayerCC) bool {
	best := int64(-1)
	s.twccMu.Lock()
	for _, a := range twccArrivals(fb) {
		snt := s.twccSent[a.seq%uint16(len(s.twccSent))]
		if !snt.set || snt.seq != a.seq {
			continue
		}
		owd := a.us/1000 - snt.at.UnixMilli() // ms, plus a constant clock offset
		if s.twccBase == 0 {
			s.twccBase = owd - 1000 // keep readings positive (the floor treats -1 as none)
		}
		if v := owd - s.twccBase; v > 0 && (best < 0 || v < best) {
			best = v
		}
	}
	if debugLog && s.twccLogged < 40 {
		s.twccLogged++
		arr := twccArrivals(fb)
		dlog("twcc #%d: ref %d, %d arrivals, best %d ms (first seq %d at %d µs, last at %d µs)", fb.FbPktCount, fb.ReferenceTime, len(arr), best,
			fb.BaseSequenceNumber, func() int64 {
				if len(arr) > 0 {
					return arr[0].us
				}
				return 0
			}(), func() int64 {
				if len(arr) > 0 {
					return arr[len(arr)-1].us
				}
				return 0
			}())
	}
	s.twccMu.Unlock()
	if best < 0 {
		return false
	}
	now := time.Now()
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	before := s.twccFloor.Queue(now)
	s.twccFloor.Add(now, best)
	after := s.twccFloor.Queue(now)
	s.lastTWCC = now
	return before >= 0 && after-before > twccJump
}

// A rise in the transport-cc queue reading this big between two feedback messages wakes the
// rate controller at once (ratectl's own threshold for a sudden capacity drop).
const twccJump = 150

// A packet number seen again this soon is a resend, not the ring wrapping round (4096
// numbers last well over this even at 50 Mbit/s).
const twccResendKeep = 2 * time.Second
