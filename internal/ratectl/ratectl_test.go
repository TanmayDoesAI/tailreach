package ratectl

import (
	"math/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtcp"
)

// simLink is a fluid model of a bottleneck: the encoder sends min(rate, demand), the
// link drains at capacity, anything above it queues (tail drop past maxQueue), and a
// probe sees base RTT + queue + jitter, one tick late, like the real probe.
type simLink struct {
	capacity func(t time.Duration) int64 // bits/s
	baseRTT  func(t time.Duration) int64 // ms
	demand   func(t time.Duration) int64 // what the content needs, bits/s
	jitterMs int64
}

type simResult struct {
	t       []time.Duration
	rate    []int64
	queueMs []int64
	sent    []int64
	lossPct []float64
}

const tick = 250 * time.Millisecond

func runSim(l simLink, d time.Duration, seed int64) simResult {
	rng := rand.New(rand.NewSource(seed))
	c := New(500_000, 20_000_000, 3_000_000)
	var f RTTFloor
	start := time.Unix(1_000_000, 0)
	var r simResult
	queueBits, loss, prevQ := 0.0, 0.0, int64(-1)
	sentWin := []int64{}
	for t := time.Duration(0); t < d; t += tick {
		now := start.Add(t)
		capBps := float64(l.capacity(t))
		send := float64(min(c.rate, l.demand(t)))
		queueBits += (send - capBps) * tick.Seconds()
		loss = 0
		maxQ := capBps * 0.5 // half a second of buffer
		if queueBits > maxQ {
			loss = (queueBits - maxQ) / (send * tick.Seconds())
			queueBits = maxQ
		}
		queueBits = max(queueBits, 0)
		qMs := int64(queueBits / capBps * 1000)
		jit := int64(0)
		if l.jitterMs > 0 {
			jit = rng.Int63n(l.jitterMs)
		}
		f.Add(now, l.baseRTT(t)+qMs+jit)

		sentWin = append(sentWin, int64(send))
		if len(sentWin) > 4 {
			sentWin = sentWin[1:]
		}
		var sentBps int64
		for _, s := range sentWin {
			sentBps += s
		}
		sentBps /= int64(len(sentWin))

		c.Step(Sample{Now: now, QueueMs: prevQ, Loss: loss, SentBps: sentBps})
		prevQ = f.Queue(now)

		r.t = append(r.t, t)
		r.rate = append(r.rate, c.rate)
		r.queueMs = append(r.queueMs, qMs)
		r.sent = append(r.sent, int64(send))
		r.lossPct = append(r.lossPct, loss*100)
	}
	return r
}

func flat(v int64) func(time.Duration) int64 { return func(time.Duration) int64 { return v } }

func (r simResult) window(from, to time.Duration) (rates, queues []int64) {
	for i, t := range r.t {
		if t >= from && t < to {
			rates = append(rates, r.rate[i])
			queues = append(queues, r.queueMs[i])
		}
	}
	return
}

func maxOf(xs []int64) int64 {
	m := int64(0)
	for _, x := range xs {
		m = max(m, x)
	}
	return m
}

func pct(xs []int64, p float64) int64 {
	s := append([]int64(nil), xs...)
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
	return s[int(p*float64(len(s)-1))]
}

// Wi-Fi with room to spare and heavy content: climb to a sharp rate, no queue.
func TestRateWiFiClimbs(t *testing.T) {
	r := runSim(simLink{capacity: flat(40_000_000), baseRTT: flat(8), demand: flat(12_000_000), jitterMs: 10}, 30*time.Second, 1)
	rates, queues := r.window(10*time.Second, 30*time.Second)
	if pct(rates, 0.5) < 10_000_000 {
		t.Errorf("rate p50 after 10 s = %d, want ≥ 10M", pct(rates, 0.5))
	}
	if pct(queues, 0.95) > 50 {
		t.Errorf("queue p95 = %d ms, want ≤ 50", pct(queues, 0.95))
	}
}

// 5G that keeps dipping: 8 Mbit/s with a 2 s dip to 1 Mbit/s every 8 s. The queue must
// stay bounded through each dip and the rate must be back within 2 s of each recovery.
func TestRate5GDips(t *testing.T) {
	capFn := func(t time.Duration) int64 {
		if t > 5*time.Second && (t%(8*time.Second)) < 2*time.Second {
			return 1_000_000
		}
		return 8_000_000
	}
	r := runSim(simLink{capacity: capFn, baseRTT: flat(40), demand: flat(12_000_000), jitterMs: 30}, 60*time.Second, 2)
	// An 8× drop fills the bottleneck before any signal can come back; what matters is
	// that the queue drains within the dip and none stands between dips.
	for dip := 16 * time.Second; dip < 56*time.Second; dip += 8 * time.Second {
		end := dip + 2*time.Second
		if _, q := r.window(dip+1500*time.Millisecond, dip+2*time.Second); maxOf(q) > 100 {
			t.Errorf("dip at %v: queue still %d ms after 1.5 s", dip, maxOf(q))
		}
		if _, q := r.window(end, dip+8*time.Second); pct(q, 0.9) > 80 {
			t.Errorf("between dips after %v: queue p90 %d ms, want ≤ 80", end, pct(q, 0.9))
		}
		rates, _ := r.window(end+2*time.Second, end+3*time.Second)
		if pct(rates, 0.5) < 4_000_000 {
			t.Errorf("2 s after the dip ending at %v: rate %d, want ≥ 4M (half the path)", end, pct(rates, 0.5))
		}
	}
}

// The path gets permanently worse (8 → 2 Mbit/s): settle near it, queue drains.
func TestRateStepDown(t *testing.T) {
	capFn := func(t time.Duration) int64 {
		if t > 15*time.Second {
			return 2_000_000
		}
		return 8_000_000
	}
	r := runSim(simLink{capacity: capFn, baseRTT: flat(40), demand: flat(12_000_000), jitterMs: 20}, 45*time.Second, 3)
	rates, queues := r.window(25*time.Second, 45*time.Second)
	if q := pct(queues, 0.9); q > 150 {
		t.Errorf("queue p90 after the drop = %d ms, want ≤ 150", q)
	}
	if p := pct(rates, 0.5); p < 1_000_000 || p > 3_000_000 {
		t.Errorf("rate p50 after the drop = %d, want 1–3M", p)
	}
}

// Wi-Fi → 5G without a reconnect: the round trip jumps 10 → 60 ms with plenty of
// bandwidth. That is not a queue; the rate must not stay at the floor.
func TestRatePathChange(t *testing.T) {
	baseFn := func(t time.Duration) int64 {
		if t > 15*time.Second {
			return 60
		}
		return 10
	}
	r := runSim(simLink{capacity: flat(30_000_000), baseRTT: baseFn, demand: flat(8_000_000), jitterMs: 15}, 40*time.Second, 4)
	rates, _ := r.window(30*time.Second, 40*time.Second)
	if p := pct(rates, 0.5); p < 4_000_000 {
		t.Errorf("rate p50 10 s after the path change = %d, want ≥ 4M", p)
	}
}

// A still screen, then heavy motion: probing above a rate that was never used must not
// overshoot into a deep queue when the content suddenly needs it.
func TestRateLightThenHeavy(t *testing.T) {
	demand := func(t time.Duration) int64 {
		if t > 20*time.Second {
			return 15_000_000
		}
		return 400_000
	}
	r := runSim(simLink{capacity: flat(4_000_000), baseRTT: flat(30), demand: demand, jitterMs: 20}, 40*time.Second, 5)
	_, queues := r.window(20*time.Second, 40*time.Second)
	if q := maxOf(queues); q > 500 {
		t.Errorf("queue max after motion starts = %d ms, want ≤ 500", q)
	}
	if q := pct(queues[8:], 0.9); q > 150 {
		t.Errorf("queue p90 after motion settles = %d ms, want ≤ 150", q)
	}
}

// A blackout (tunnel, lift): no capacity for 3 s. Come back fast afterwards.
func TestRateBlackout(t *testing.T) {
	capFn := func(t time.Duration) int64 {
		if t > 15*time.Second && t < 18*time.Second {
			return 1 // effectively nothing
		}
		return 8_000_000
	}
	r := runSim(simLink{capacity: capFn, baseRTT: flat(40), demand: flat(12_000_000), jitterMs: 20}, 30*time.Second, 6)
	rates, _ := r.window(21*time.Second, 23*time.Second)
	if p := pct(rates, 0.5); p < 4_000_000 {
		t.Errorf("rate 3–5 s after the blackout = %d, want ≥ 4M", p)
	}
}

func TestRttFloorQueue(t *testing.T) {
	var f RTTFloor
	now := time.Unix(0, 0)
	for i := 0; i < 20; i++ {
		f.Add(now, 40)
		now = now.Add(tick)
	}
	f.Add(now, 240)
	f.Add(now.Add(tick), 240)
	if q := f.Queue(now.Add(tick)); q != 200 {
		t.Fatalf("queue = %d, want 200", q)
	}
	if q := f.Queue(now.Add(5 * time.Second)); q != -1 {
		t.Fatalf("stale queue = %d, want -1", q)
	}
}

func TestNackLimiter(t *testing.T) {
	var rate atomic.Int64
	rate.Store(960_000) // budget: 30 packets a second
	l := &nackLimiter{rateBps: &rate, sent: map[uint16]nackRec{}}
	now := time.Unix(0, 0)
	ask := func(seqs ...uint16) []uint16 {
		nk := &rtcp.TransportLayerNack{Nacks: rtcp.NackPairsFromSequenceNumbers(seqs)}
		l.trim(nk, now)
		var out []uint16
		for _, p := range nk.Nacks {
			out = append(out, p.PacketList()...)
		}
		return out
	}
	if got := ask(1, 2, 3); len(got) != 3 {
		t.Fatalf("first ask: resend %v, want all three", got)
	}
	if got := ask(1, 2, 3); len(got) != 0 {
		t.Fatalf("same packets within a round trip: resend %v, want none", got)
	}
	now = now.Add(200 * time.Millisecond)
	if got := ask(1); len(got) != 1 {
		t.Fatalf("second resend: %v, want it", got)
	}
	now = now.Add(200 * time.Millisecond)
	if got := ask(1); len(got) != 0 {
		t.Fatalf("third resend of one packet: %v, want none", got)
	}
	now = now.Add(time.Second)
	var many []uint16
	for i := uint16(100); i < 400; i++ {
		many = append(many, i)
	}
	if got := ask(many...); len(got) > 31 {
		t.Fatalf("a storm of 300 asks: resent %d, want ≤ the 30/s budget", len(got))
	}
}

func TestNackLimiterDroppable(t *testing.T) {
	var rate atomic.Int64
	rate.Store(10_000_000)
	l := &nackLimiter{rateBps: &rate, sent: map[uint16]nackRec{}, drop: func(seq uint16) bool { return seq%2 == 0 }}
	nk := &rtcp.TransportLayerNack{Nacks: rtcp.NackPairsFromSequenceNumbers([]uint16{1, 2, 3, 4})}
	l.trim(nk, time.Unix(0, 0))
	var got []uint16
	for _, p := range nk.Nacks {
		got = append(got, p.PacketList()...)
	}
	if len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Errorf("resend %v, want only 1 and 3 (2 and 4 are droppable)", got)
	}
}

// A queue that jumps in one sample is a sudden capacity drop: cut hard at once and say
// so (Severe), rather than wait a tick for it to read as deep.
func TestRateQueueJump(t *testing.T) {
	c := New(500_000, 20_000_000, 16_000_000)
	now := time.Unix(1_000_000, 0)
	c.Step(Sample{Now: now, QueueMs: 5, SentBps: 16_000_000})
	r := c.Step(Sample{Now: now.Add(tick), QueueMs: 175, SentBps: 16_000_000})
	if !c.Severe || r != 4_000_000 {
		t.Errorf("queue 5 → 175 ms: rate %d severe %v, want 4M and severe", r, c.Severe)
	}
	if c.Step(Sample{Now: now.Add(2 * tick), QueueMs: 20}); c.Severe {
		t.Error("severe after the queue drained")
	}
}

// Loss reported just after a cut that already drained the queue is about the overflow
// that cut answered: it must not cut again.
func TestRateStaleLoss(t *testing.T) {
	c := New(500_000, 20_000_000, 16_000_000)
	now := time.Unix(1_000_000, 0)
	c.Step(Sample{Now: now, QueueMs: 5})
	cut := c.Step(Sample{Now: now.Add(tick), QueueMs: 400})
	if r := c.Step(Sample{Now: now.Add(3 * tick), QueueMs: 10, Loss: 0.6}); r < cut {
		t.Errorf("stale loss cut again: %d after %d", r, cut)
	}
	// The same loss with the queue still deep is real.
	c = New(500_000, 20_000_000, 16_000_000)
	c.Step(Sample{Now: now, QueueMs: 5})
	cut = c.Step(Sample{Now: now.Add(tick), QueueMs: 400})
	if r := c.Step(Sample{Now: now.Add(3 * tick), QueueMs: 450, Loss: 0.6}); r >= cut {
		t.Errorf("loss with a deep queue didn't cut: %d after %d", r, cut)
	}
}

// A far-away Mac (250 ms round trip): cuts, recoveries and probes wait for a round trip's
// worth of feedback, and a nearby one keeps the 5G timings.
func TestWaitsFollowRTT(t *testing.T) {
	cut, rec, probe := waits(30)
	if cut != cutEvery || rec != recoverAfter || probe != probeEvery {
		t.Errorf("nearby: %v %v %v", cut, rec, probe)
	}
	cut, rec, probe = waits(250)
	if cut != 400*time.Millisecond || rec != 600*time.Millisecond || probe != time.Second {
		t.Errorf("250 ms: %v %v %v", cut, rec, probe)
	}
	cut, rec, probe = waits(400)
	if cut != 550*time.Millisecond || rec != 800*time.Millisecond || probe != 1600*time.Millisecond {
		t.Errorf("400 ms: %v %v %v", cut, rec, probe)
	}
	now := time.Unix(1000, 0)
	c := New(500_000, 20_000_000, 8_000_000)
	c.Step(Sample{Now: now, QueueMs: 200, RTTMs: 400})
	r := c.Step(Sample{Now: now.Add(450 * time.Millisecond), QueueMs: 250, RTTMs: 400})
	if r != 8_000_000*75/100 {
		t.Errorf("cut again before the first could show: %d", r)
	}
	if NackSpacing(0) != nackSpacing || NackSpacing(250) != 300*time.Millisecond {
		t.Errorf("nack spacing %v %v", NackSpacing(0), NackSpacing(250))
	}
}
