package ratectl

import "time"

// Controller steers the encoder on the WebRTC path. It is built for links that drop and
// come back often (5G): cut fast on real congestion, return to the last rate that
// ran clean as soon as the dip clears, and creep above it only while the path stays
// clean.
//
// Congestion is judged from what the path actually does: the uplink queue (round trip
// of a probe on the unordered data channel, minus its recent floor) and packet loss
// (from transport-wide feedback). GCC's own estimate is not used: on an
// application-limited screen stream it sits far below what the link carries.
type Controller struct {
	min, Max int64
	rate     int64

	Good     int64     // the last rate that ran clean for goodAfter: where a dip recovers to
	verified int64     // highest rate actually sent while clean: bounds how far we probe above it
	verAt    time.Time // when verified was last raised (it fades after verifyTTL)

	CutAt int64 // the rate congestion last showed up at: probe gently near it
	cutQ  int64 // queue reading at the last cut

	cleanSince time.Time // zero while congested
	lastCut    time.Time
	lastUp     time.Time
	lastJump   time.Time // last recovery jump to good: a cut right after it means good is stale
	jumpFrom   int64     // the rate that was clean before that jump
	lastQ      int64     // the previous sample's queue (-1 = none)

	// Severe is true after a Step that saw a deep or fast-filling queue:
	// worth holding back encoding until it drains, not just encoding less.
	Severe bool
}

type Sample struct {
	Now     time.Time
	QueueMs int64   // standing queue on the path, ms (-1 = no probe reading)
	Loss    float64 // fraction lost, 0..1
	SentBps int64   // what went out in the last second
	RTTMs   int64   // the path's base round trip, ms (0 = not known): a far-away Mac
	// (a Mac mini across the country) sees each change's effect a round trip later, so
	// the controller waits at least that long before judging it.
}

// waits stretches the controller's timings for a long round trip. Up to ~150 ms they are
// as tuned on 5G; beyond it a cut needs a round trip to show in the queue, and a probe up
// a few, before the next decision can see what it did.
func waits(rttMs int64) (cut, recover, probe time.Duration) {
	rtt := time.Duration(max(0, rttMs)) * time.Millisecond
	return max(cutEvery, rtt+150*time.Millisecond), max(recoverAfter, 2*rtt), max(probeEvery, 4*rtt)
}

const (
	queueCongested = 80  // ms of standing queue that counts as congestion (5G jitter sits below)
	QueueSevere    = 300 // ms: cut harder
	lossCongested  = 0.05
	lossSevere     = 0.15
	cutEvery       = 400 * time.Millisecond  // let a cut take effect before judging again
	queueJump      = 150                     // ms the queue grew by in one sample: a sudden drop in capacity
	staleLoss      = 1200 * time.Millisecond // loss reported this soon after a cut that drained the queue predates it
	goodAfter      = 2 * time.Second
	recoverAfter   = 600 * time.Millisecond // clean this long before jumping back up
	recoverEvery   = 400 * time.Millisecond
	probeAfter     = time.Second
	probeEvery     = time.Second
	verifyTTL      = 30 * time.Second
	probeHeadroom  = 2         // probe up to this many times the verified rate
	probeFloor     = 3_000_000 // ...or this, whichever is higher
)

func New(min, max, start int64) *Controller {
	return &Controller{min: min, Max: max, rate: start, lastQ: -1}
}

// Step takes one sample (four a second) and returns the encoder bitrate.
func (c *Controller) Step(s Sample) int64 {
	if s.Loss > 0 && !c.lastCut.IsZero() && s.Now.Sub(c.lastCut) < staleLoss && s.QueueMs >= 0 && s.QueueMs <= queueCongested {
		// Receiver reports come about a second apart: this loss is from the overflow the
		// last cut already answered (the queue has drained since). Cutting again for it
		// would take the rate far below what the path carries.
		s.Loss = 0
	}
	// A queue that grew this much in one sample means the capacity just fell a long way
	// (5G handover, a dip): it will be deep by the next sample. Act now.
	cutWait, recoverWait, probeWait := waits(s.RTTMs)
	jumped := c.lastQ >= 0 && s.QueueMs-c.lastQ > queueJump
	c.lastQ = s.QueueMs
	congested := s.QueueMs > queueCongested || s.Loss > lossCongested
	severe := s.QueueMs > QueueSevere || s.Loss > lossSevere || jumped
	c.Severe = s.QueueMs > QueueSevere || jumped // loss alone may be the radio, not a queue

	if congested {
		news := !c.cleanSince.IsZero() || c.lastCut.IsZero() // first congested sample after a clean stretch
		c.cleanSince = time.Time{}
		// Follow-up cuts only while the queue is still growing: one that is
		// draining after the last cut needs no second cut.
		draining := !news && s.Now.Sub(c.lastCut) < time.Second && s.QueueMs <= c.cutQ && s.Loss <= lossCongested
		if s.Now.Sub(c.lastCut) >= cutWait && !draining {
			if news {
				c.CutAt = c.rate
				if c.rate*10 >= c.Good*9 {
					// It broke at (or above) the good rate itself, not in a dip well
					// below it: good was optimistic. Recover to just under it.
					c.Good = c.rate * 85 / 100
				}
			}
			// A deep queue means we're sending several times what the path carries:
			// get under it in one or two steps. The way back up is fast, so
			// undershooting costs a second, overshooting costs seconds of lag.
			f := int64(75)
			if severe {
				f = 25
			}
			if !c.lastJump.IsZero() && s.Now.Sub(c.lastJump) < 1500*time.Millisecond {
				// Jumped back up and it didn't hold: the path is worse than before the
				// dip. What ran clean just before the jump is the new good rate.
				// (cutAt keeps the rate that failed, so the climb back is only gentle
				// near that, not from here.)
				c.Good = max(c.min, c.jumpFrom)
				c.lastJump = time.Time{}
			}
			c.rate = max(c.min, c.rate*f/100)
			c.lastCut, c.cutQ = s.Now, s.QueueMs
		}
		return c.rate
	}

	if c.cleanSince.IsZero() {
		c.cleanSince = s.Now
	}
	clean := s.Now.Sub(c.cleanSince)
	if clean >= goodAfter && c.rate > c.Good {
		c.Good = c.rate // only a failed jump back (above) lowers it
	}
	if s.QueueMs >= 0 && s.SentBps > c.verified {
		c.verified, c.verAt = s.SentBps, s.Now
	} else if s.Now.Sub(c.verAt) > verifyTTL {
		c.verified, c.verAt = max(s.SentBps, c.verified*9/10), s.Now
	}

	switch {
	case c.rate < c.Good && clean >= recoverWait && s.Now.Sub(c.lastUp) >= recoverEvery:
		// A dip has cleared: straight back toward the rate that held before it.
		c.jumpFrom = c.rate
		c.rate = min(c.Good, c.rate*2)
		c.lastUp, c.lastJump = s.Now, s.Now
	case c.rate >= c.Good && clean >= probeAfter && s.Now.Sub(c.lastUp) >= probeWait && s.QueueMs >= 0:
		ceiling := min(c.Max, max(int64(probeFloor), c.verified*probeHeadroom))
		next := c.rate * 12 / 10
		if c.CutAt > 0 {
			// Fast up to just under where it last broke, then edge past it.
			if edge := c.CutAt * 95 / 100; c.rate < edge {
				next = min(next, edge)
			} else {
				next = c.rate * 105 / 100
			}
		}
		if c.rate < ceiling {
			c.rate = min(ceiling, next)
			c.lastUp = s.Now
		}
		if c.Good > c.CutAt*11/10 {
			c.CutAt = 0 // held clean well above it: that limit is gone
		}
	}
	return c.rate
}

// RTTFloor turns probe round trips into a standing-queue reading: the latest round
// trip (averaged over two samples) minus the best one in the last floorWindow. When
// the path itself changes (Wi-Fi to 5G), every sample is higher and that would read
// as a queue forever, so a floor that even the best recent samples stay well above
// for rebaseAfter is replaced by the recent best.
type RTTFloor struct {
	samples  []rttSample
	elevated time.Time
}

type rttSample struct {
	at  time.Time
	rtt int64
}

const (
	floorWindow = 10 * time.Second
	rebaseAfter = 4 * time.Second
	recentSpan  = 2 * time.Second
)

func (f *RTTFloor) Add(now time.Time, rtt int64) {
	f.samples = append(f.samples, rttSample{now, rtt})
	i := 0
	for i < len(f.samples) && now.Sub(f.samples[i].at) > floorWindow {
		i++
	}
	f.samples = f.samples[i:]

	floor, recent := f.min(now, floorWindow), f.min(now, recentSpan)
	if recent-floor > queueCongested {
		if f.elevated.IsZero() {
			f.elevated = now
		} else if now.Sub(f.elevated) >= rebaseAfter {
			j := 0
			for j < len(f.samples) && now.Sub(f.samples[j].at) > recentSpan {
				j++
			}
			f.samples = f.samples[j:]
			f.elevated = time.Time{}
		}
	} else {
		f.elevated = time.Time{}
	}
}

func (f *RTTFloor) min(now time.Time, span time.Duration) int64 {
	m := int64(-1)
	for _, s := range f.samples {
		if now.Sub(s.at) <= span && (m < 0 || s.rtt < m) {
			m = s.rtt
		}
	}
	return m
}

// Base is the path's lowest round trip in the floor window, ms (0 with no samples).
func (f *RTTFloor) Base(now time.Time) int64 {
	return max(0, f.min(now, floorWindow))
}

// queue is the standing queue in ms, or -1 with no recent sample.
func (f *RTTFloor) Queue(now time.Time) int64 {
	n := len(f.samples)
	if n == 0 || now.Sub(f.samples[n-1].at) > 1500*time.Millisecond {
		return -1
	}
	last := f.samples[n-1].rtt
	if n >= 2 {
		last = (last + f.samples[n-2].rtt) / 2
	}
	return max(0, last-f.min(now, floorWindow))
}
