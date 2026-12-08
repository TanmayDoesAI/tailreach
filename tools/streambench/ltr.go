package main

import (
	"encoding/binary"
	"sync"
	"time"

	"github.com/pion/rtp"
)

// -ltr: the bench handles losses the way the viewer's direct video does (app.js): it reads
// each frame's tag (an SEI message, see internal/server/frametag.go), decodes in order, waits
// 100 ms on a gap for the missing frame, then asks for a repair (lost) and drops frames until
// one arrives; it acknowledges LTR frames once they are complete (lack). With -ltr the start
// message asks for LTR (and -layers for temporal layers), so repairs are small P-frames.
//
// A frame runs from its tag packet (the first after any parameter sets) to the packet before
// the next tag; it is complete when every packet in between has arrived, resends included.

const (
	tagAck, tagRefresh, tagNoRef = 1, 2, 4
	gapWait                      = 100 * time.Millisecond
)

var tagUUID = []byte("tailreach-frame1")

type tagFrame struct {
	n, r    uint32
	flags   byte
	ts      uint32
	start   uint16 // sequence number of its tag packet
	end     uint16 // of its last packet, once the next frame's tag has come
	ended   bool
	arrived time.Time
	key     bool
}

type lossStats struct {
	Losses     int       `json:"losses"`              // gaps that needed a repair
	Repairs    []float64 `json:"repair_ms,omitempty"` // loss declared → repair complete
	RepairKB   []float64 `json:"repair_kb,omitempty"` // size of each repair frame
	RepairKeys int       `json:"repair_keyframes"`    // repairs that were keyframes (not LTR refreshes)
	FrozenMs   float64   `json:"frozen_ms"`           // time spent waiting for repairs
	Acks       int       `json:"acks"`
	Asks       int       `json:"asks"`
}

type ltrViewer struct {
	b  *bench
	mu sync.Mutex

	got     map[uint16]bool // sequence numbers received
	bytes   map[uint32]int  // payload bytes per RTP timestamp
	keys    map[uint32]bool // RTP timestamps that carried an IDR
	frames  []*tagFrame     // waiting to be "decoded", in frame-number order
	last    *tagFrame       // last decoded
	lost    bool
	lostAt  time.Time
	askedAt time.Time
	st      lossStats
}

func newLTRViewer(b *bench) *ltrViewer {
	v := &ltrViewer{b: b, got: map[uint16]bool{}, bytes: map[uint32]int{}, keys: map[uint32]bool{}}
	go func() {
		for range time.Tick(10 * time.Millisecond) {
			v.mu.Lock()
			v.step(time.Now())
			v.mu.Unlock()
		}
	}()
	return v
}

// readTag parses our SEI tag from a single-NAL RTP payload (H.264 type 6).
func readTag(p []byte) (n, r uint32, flags byte, ok bool) {
	if len(p) < 2 || p[0]&0x1f != 6 {
		return
	}
	var rbsp []byte
	z := 0
	for _, c := range p[1:] {
		if z >= 2 && c == 3 {
			z = 0
			continue
		}
		rbsp = append(rbsp, c)
		if c == 0 {
			z++
		} else {
			z = 0
		}
	}
	if len(rbsp) < 27 || rbsp[0] != 5 || rbsp[1] != 25 || string(rbsp[2:18]) != string(tagUUID) {
		return
	}
	return binary.BigEndian.Uint32(rbsp[18:]), binary.BigEndian.Uint32(rbsp[22:]), rbsp[26], true
}

func (v *ltrViewer) onPacket(pkt *rtp.Packet, now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.got[pkt.SequenceNumber] = true
	v.bytes[pkt.Timestamp] += len(pkt.Payload)
	if hasIDR(pkt.Payload) {
		v.keys[pkt.Timestamp] = true
	}
	if n, r, flags, ok := readTag(pkt.Payload); ok {
		f := &tagFrame{n: n, r: r, flags: flags, ts: pkt.Timestamp, start: pkt.SequenceNumber, arrived: now}
		for _, g := range v.frames {
			if g.n+1 == n && !g.ended {
				g.end, g.ended = pkt.SequenceNumber-1, true
			}
		}
		if v.last != nil && v.last.n+1 == n && !v.last.ended {
			v.last.end, v.last.ended = pkt.SequenceNumber-1, true
		}
		i := len(v.frames)
		for i > 0 && v.frames[i-1].n > n {
			i--
		}
		if i > 0 && v.frames[i-1].n == n {
			return // a resent copy of a tag already seen
		}
		v.frames = append(v.frames[:i], append([]*tagFrame{f}, v.frames[i:]...)...)
	}
	v.step(now)
}

func (v *ltrViewer) complete(f *tagFrame) bool {
	if !f.ended {
		return false
	}
	for s := f.start; ; s++ {
		if !v.got[s] {
			return false
		}
		if s == f.end {
			return true
		}
	}
}

// decodable: nothing a reference frame needs is missing, as in the viewer's tagFits.
func (v *ltrViewer) fits(f *tagFrame) bool {
	f.key = v.keys[f.ts]
	if f.key || f.flags&tagRefresh != 0 || v.last == nil {
		return true
	}
	refsBefore := f.r
	if f.flags&tagNoRef == 0 {
		refsBefore--
	}
	return f.n == v.last.n+1 || refsBefore == v.last.r
}

func (v *ltrViewer) step(now time.Time) {
	for len(v.frames) > 0 {
		f := v.frames[0]
		if v.lost {
			f.key = v.keys[f.ts]
			if !(f.key || f.flags&tagRefresh != 0) {
				if v.complete(f) || now.Sub(f.arrived) > gapWait {
					v.frames = v.frames[1:] // can't be decoded: dropped while waiting for the repair
					v.ask(now)
					continue
				}
				return
			}
			if !v.complete(f) {
				return
			}
			v.lost = false
			v.st.Repairs = append(v.st.Repairs, float64(now.Sub(v.lostAt))/float64(time.Millisecond))
			v.st.FrozenMs += float64(now.Sub(v.lostAt)) / float64(time.Millisecond)
			v.st.RepairKB = append(v.st.RepairKB, float64(v.bytes[f.ts])/1024)
			if f.key {
				v.st.RepairKeys++
			}
		}
		if v.complete(f) && v.fits(f) {
			v.decoded(f)
			continue
		}
		// Not decodable yet: wait for the missing packets or frame, then call it a loss.
		if now.Sub(f.arrived) < gapWait {
			return
		}
		if v.complete(f) && !v.fits(f) || !v.complete(f) {
			v.lost, v.lostAt = true, now
			v.st.Losses++
			v.askedAt = time.Time{}
			v.ask(now)
		}
	}
}

func (v *ltrViewer) decoded(f *tagFrame) {
	v.frames = v.frames[1:]
	v.last = f
	if f.flags&tagAck != 0 {
		v.st.Acks++
		v.b.sendMove(map[string]any{"t": "lack", "ts": f.ts})
	}
	delete(v.bytes, f.ts-90000*5) // forget long-gone frames now and then
}

func (v *ltrViewer) ask(now time.Time) {
	if now.Sub(v.askedAt) < 300*time.Millisecond {
		return
	}
	v.askedAt = now
	v.st.Asks++
	v.b.sendInput(map[string]any{"t": "lost"})
}

func (v *ltrViewer) stats() *lossStats {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.lost {
		v.st.FrozenMs += float64(time.Since(v.lostAt)) / float64(time.Millisecond)
	}
	st := v.st
	return &st
}
