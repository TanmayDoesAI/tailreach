package server

import (
	"testing"
	"time"

	"github.com/pion/rtcp"
)

func TestTWCCArrivals(t *testing.T) {
	fb := &rtcp.TransportLayerCC{
		BaseSequenceNumber: 65534, // wraps
		PacketStatusCount:  6,
		ReferenceTime:      10, // 640 ms
		PacketChunks: []rtcp.PacketStatusChunk{
			&rtcp.RunLengthChunk{Type: rtcp.TypeTCCRunLengthChunk, PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta, RunLength: 2},
			&rtcp.StatusVectorChunk{Type: rtcp.TypeTCCStatusVectorChunk, SymbolSize: rtcp.TypeTCCSymbolSizeTwoBit,
				SymbolList: []uint16{rtcp.TypeTCCPacketNotReceived, rtcp.TypeTCCPacketReceivedLargeDelta, rtcp.TypeTCCPacketReceivedSmallDelta,
					rtcp.TypeTCCPacketReceivedSmallDelta, rtcp.TypeTCCPacketReceivedSmallDelta}}, // last two are past the count
		},
		RecvDeltas: []*rtcp.RecvDelta{{Delta: 1000}, {Delta: 250}, {Delta: -500}, {Delta: 2000}},
	}
	got := twccArrivals(fb)
	want := []twccArrival{{65534, 641_000}, {65535, 641_250}, {1, 640_750}, {2, 642_750}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("arrival %d: got %v, want %v", i, got[i], want[i])
		}
	}
}

// One-way delays growing by 200 ms between feedback messages read as a queue and raise the alarm.
func TestTWCCQueueJump(t *testing.T) {
	s := &rtcSession{}
	base := time.Now()
	send := func(seq uint16, at time.Time) {
		s.twccSent[seq%uint16(len(s.twccSent))] = twccSend{seq, at, true}
	}
	fbFor := func(seq uint16, arrMs int64) *rtcp.TransportLayerCC {
		return &rtcp.TransportLayerCC{BaseSequenceNumber: seq, PacketStatusCount: 1, ReferenceTime: uint32(arrMs / 64),
			PacketChunks: []rtcp.PacketStatusChunk{&rtcp.RunLengthChunk{PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta, RunLength: 1}},
			RecvDeltas:   []*rtcp.RecvDelta{{Delta: (arrMs % 64) * 1000}}}
	}
	// Arrival clock: receiver ms = send unix ms - offset + delay.
	offset := base.UnixMilli() - 5000
	for i := 0; i < 8; i++ {
		at := base.Add(time.Duration(i) * 50 * time.Millisecond)
		send(uint16(i), at)
		if s.onTWCC(fbFor(uint16(i), at.UnixMilli()-offset+30)) {
			t.Fatalf("alarm on a steady path (feedback %d)", i)
		}
	}
	at := base.Add(400 * time.Millisecond)
	send(8, at)
	s.onTWCC(fbFor(8, at.UnixMilli()-offset+230))
	send(9, at)
	if !s.onTWCC(fbFor(9, at.UnixMilli()-offset+430)) {
		t.Error("no alarm when the one-way delay jumped by 200 ms twice")
	}
	if q := s.twccFloor.Queue(time.Now()); q < 250 {
		t.Errorf("queue reading %d ms, want about 300", q)
	}
}
