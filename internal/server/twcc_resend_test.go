package server

import (
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
)

// A resend carries its packet's transport-wide number again; the send time kept must be the
// first one, or a copy that did arrive reads a round trip too fast and poisons the floor.
func TestTWCCKeepsFirstSendTime(t *testing.T) {
	s := &rtcSession{}
	r := &twccRecorder{s: s}
	w := r.BindLocalStream(&interceptor.StreamInfo{RTPHeaderExtensions: []interceptor.RTPHeaderExtension{{URI: sdp.TransportCCURI, ID: 5}}},
		interceptor.RTPWriterFunc(func(*rtp.Header, []byte, interceptor.Attributes) (int, error) { return 0, nil }))
	send := func(seq uint16) {
		h := &rtp.Header{}
		h.SetExtension(5, []byte{byte(seq >> 8), byte(seq)})
		w.Write(h, nil, nil)
	}
	send(42)
	first := s.twccSent[42].at
	time.Sleep(20 * time.Millisecond)
	send(42) // the resend
	if got := s.twccSent[42].at; !got.Equal(first) {
		t.Fatalf("send time moved to the resend's: %v later", got.Sub(first))
	}
	send(43)
	if !s.twccSent[43].set || s.twccSent[43].seq != 43 {
		t.Fatal("a new number wasn't recorded")
	}
}
