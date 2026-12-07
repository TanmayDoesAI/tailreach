package server

import (
	"context"
	"net"
	"sync"
	"time"
)

// The rate a viewer's last stream ran clean at, kept (in memory only) per viewer and network
// path, so a reconnect over the same path starts near it instead of climbing from
// rtcStartRate again: about ten seconds of soft video after every 5G blip otherwise.
var goodRates struct {
	sync.Mutex
	m map[string]goodRate
}

type goodRate struct {
	bps int64
	at  time.Time
}

const (
	goodRateTTL   = 30 * time.Minute
	goodRateShare = 70 // % of the remembered rate to start at: the path may have got worse
)

func rememberGoodRate(key string, bps int64) {
	if key == "" || bps <= 0 {
		return
	}
	goodRates.Lock()
	defer goodRates.Unlock()
	if goodRates.m == nil {
		goodRates.m = map[string]goodRate{}
	}
	goodRates.m[key] = goodRate{bps, time.Now()}
}

// startRateFor is where a new stream on this path starts: rtcStartRate, or a share of the
// rate it last ran clean at if that's higher and recent.
func startRateFor(key string) int64 {
	goodRates.Lock()
	defer goodRates.Unlock()
	g, ok := goodRates.m[key]
	if !ok || time.Since(g.at) > goodRateTTL {
		return rtcStartRate
	}
	return max(rtcStartRate, g.bps*goodRateShare/100)
}

// rateKey names a viewer's network path: the device, how it reaches us (direct, peer
// relay, which DERP), and for a direct path the address it comes from, so the same phone
// on Wi-Fi and on 5G remember separate rates. "" when unknown: nothing is remembered.
func (a *app) rateKey(ctx context.Context, viewer, remoteAddr string) string {
	if a.lc == nil {
		return ""
	}
	who, err := a.lc.WhoIs(ctx, remoteAddr)
	if err != nil || who.Node == nil {
		return ""
	}
	st, err := a.lc.Status(ctx)
	if err != nil {
		return ""
	}
	ps := st.Peer[who.Node.Key]
	switch {
	case ps == nil:
		return ""
	case ps.CurAddr != "":
		host, _, _ := net.SplitHostPort(ps.CurAddr)
		return viewer + "|direct|" + host
	case ps.PeerRelay != "":
		return viewer + "|peer relay|" + ps.PeerRelay
	case ps.Relay != "":
		return viewer + "|relay|" + ps.Relay
	}
	return ""
}
