package server

import (
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func pacedSession(t *testing.T, rateBps int64) *rtcSession {
	t.Helper()
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000}, "v", "s")
	if err != nil {
		t.Fatal(err)
	}
	s := &rtcSession{track: track, done: make(chan struct{}), sendq: make(chan pacedFrame, 256)}
	s.rateBps.Store(rateBps)
	go s.sendLoop()
	t.Cleanup(func() { close(s.done) })
	return s
}

func frameOf(bytes int) []*rtp.Packet {
	var pkts []*rtp.Packet
	for bytes > 0 {
		n := min(bytes, 1200)
		pkts = append(pkts, &rtp.Packet{Payload: make([]byte, n)})
		bytes -= n
	}
	return pkts
}

// sendTime is how long the pacer takes to send one frame of this size.
func sendTime(s *rtcSession, bytes int, unpaced bool) time.Duration {
	pkts := frameOf(bytes)
	size := 0
	for _, p := range pkts {
		size += len(p.Payload)
	}
	start := time.Now()
	s.backlog.Add(int64(size))
	s.sendq <- pacedFrame{pkts: pkts, unpaced: unpaced}
	for s.backlog.Load() > 0 {
		time.Sleep(100 * time.Microsecond)
	}
	return time.Since(start)
}

// The pacer must hold its rate, not the timer's: sleeping a fraction of a millisecond per
// packet, oversleeping would quietly slow every big frame down to about a packet a ms.
func TestPacerRate(t *testing.T) {
	s := pacedSession(t, 20_000_000) // paced at 50 Mbit/s
	time.Sleep(10 * time.Millisecond)

	// A 400 KB keyframe: about 64 ms at 50 Mbit/s (counting RTP headers).
	if d := sendTime(s, 400_000, false); d < 45*time.Millisecond || d > 110*time.Millisecond {
		t.Errorf("400 KB keyframe took %v, want about 65 ms", d)
	}
	time.Sleep(10 * time.Millisecond) // the burst allowance refills

	// A typical 12 KB P-frame fits in the burst: out at once.
	if d := sendTime(s, 12_000, false); d > 5*time.Millisecond {
		t.Errorf("12 KB frame took %v, want under 5 ms", d)
	}
	// Unpaced (a connection's first keyframe): as fast as it can be written.
	if d := sendTime(s, 400_000, true); d > 30*time.Millisecond {
		t.Errorf("unpaced 400 KB took %v, want under 30 ms", d)
	}
}

// A steady 60 fps stream at the full rate: no frame should wait long for the pacer.
func TestPacerSteadyStream(t *testing.T) {
	if testing.Short() {
		t.Skip("timing")
	}
	s := pacedSession(t, 20_000_000)
	var worst time.Duration
	var times []time.Duration
	for i := 0; i < 120; i++ {
		size := 30_000 // 20 Mbit/s over 60 frames is about 42 KB; most frames are smaller
		if i%30 == 0 {
			size = 120_000 // the odd big one (a scroll)
		}
		d := sendTime(s, size, false)
		times = append(times, d)
		worst = max(worst, d)
		time.Sleep(max(0, 16*time.Millisecond-d))
	}
	if worst > 40*time.Millisecond {
		t.Errorf("worst frame waited %v, want under 40 ms (all: %v)", worst, times)
	}
}

// The stream's first second: the encoder makes several times its 3 Mbit/s target (it
// did, ~15 Mbit/s, measured), and the pace has to follow what it makes, not queue it.
func TestPacerFollowsEncoder(t *testing.T) {
	if testing.Short() {
		t.Skip("timing")
	}
	s := pacedSession(t, 3_000_000) // paced at the 12 Mbit/s floor
	for i := 0; i < 60; i++ {       // 60 x 32 KB in a second, as the encoder hands them over
		pkts := frameOf(32_000)
		s.mu.Lock()
		s.noteProduced(32_000, time.Now())
		s.mu.Unlock()
		s.backlog.Add(32_000)
		s.sendq <- pacedFrame{pkts: pkts}
		time.Sleep(16 * time.Millisecond)
	}
	start := time.Now()
	for s.backlog.Load() > 0 {
		time.Sleep(100 * time.Microsecond)
	}
	if lag := time.Since(start); lag > 40*time.Millisecond {
		t.Errorf("the last frame went out %v after it was made: the pacer fell behind the encoder", lag)
	}
}
