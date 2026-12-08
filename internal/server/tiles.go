package server

import "github.com/pion/webrtc/v4"

// Still tiles (opt-in, ?tiles=1 on direct video): once part of the screen has stopped
// changing, the helper sends it again as a lossless PNG of the captured pixels, which the
// viewer draws over the video. Text then reads exactly as on the Mac, full colour, on
// any browser, whatever the video codec makes of it.
//
// The helper only sends what tailreach allows it (tilecredit, below), so tiles never
// crowd out the video or input: only with the path clear, and mostly while the screen is
// still. Every frame says which cells changed (tilesTag), and the viewer drops a tile as
// soon as a newer frame changes its cell, so a tile never lingers over moving content.
//
// helper → tailreach: [6][u32 capture number][u16 cell][u16 x][u16 y][u16 w][u16 h][u16 frame w][u16 frame h][PNG]
// sent as is (without the type byte) on the "tiles" data channel: reliable and ordered.
const (
	tilesBufferedMax = 512 << 10 // bytes waiting on the tiles channel past which no credit is given
	tilesQueueMax    = 100       // ms of path queue past which no credit is given
	tilesShareIdle   = 0.6       // share of the rate tiles may use while video is light
	tilesShareBusy   = 0.15      // ...and while video is using most of it
	tileMsgMin       = 1 + 18    // header, before the PNG
)

// sendTile passes a helper tile message to the viewer. Dropped if the channel isn't open
// or is backed up: the credit should have prevented that, and a lost tile only means text
// stays as sharp as the video made it.
func (s *rtcSession) sendTile(msg []byte) {
	dc := s.tiles.Load()
	if dc == nil || len(msg) < tileMsgMin || dc.ReadyState() != webrtc.DataChannelStateOpen {
		return
	}
	if dc.BufferedAmount() > tilesBufferedMax {
		dlog("tile dropped: channel backed up")
		return
	}
	dc.Send(msg[1:])
}

// tileCredit is how many tile bytes the helper may send in the next period of ms
// milliseconds: none unless the path is clear, a little while video is busy, more while
// the screen is still. rate is the controller's bitrate, videoBps what video sent lately.
func tileCredit(rate, videoBps, queueMs int64, buffered uint64, ms int) int {
	if rate <= 0 || queueMs > tilesQueueMax || buffered > tilesBufferedMax/2 {
		return 0
	}
	share := tilesShareIdle
	if videoBps > rate/2 {
		share = tilesShareBusy
	}
	return int(float64(rate) * share / 8 * float64(ms) / 1000)
}

// tilesBuffered is what still waits on the tiles channel, or false if there's none open.
func (s *rtcSession) tilesBuffered() (uint64, bool) {
	dc := s.tiles.Load()
	if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen {
		return 0, false
	}
	return dc.BufferedAmount(), true
}
