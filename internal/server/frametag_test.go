package server

import (
	"bytes"
	"testing"
)

// unescape undoes appendEscaped, as a decoder (and the viewer) does.
func unescape(b []byte) []byte {
	var out []byte
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		out = append(out, c)
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

func TestFrameTag(t *testing.T) {
	for _, hevc := range []bool{false, true} {
		for _, n := range []uint32{0, 1, 0x100, 0x10000, 0x01000000, 0xffffffff} {
			nal := frameTag(hevc, 1, n, ^n, tagAck|tagRefresh)
			hdr := 1
			if hevc {
				hdr = 2
				if nal[0]>>1&0x3f != 39 {
					t.Fatalf("HEVC NAL type %d", nal[0]>>1&0x3f)
				}
			} else if nal[0]&0x1f != 6 {
				t.Fatalf("H.264 NAL type %d", nal[0]&0x1f)
			}
			body := nal[hdr:]
			for i := 2; i < len(body); i++ {
				if body[i-2] == 0 && body[i-1] == 0 && body[i] <= 3 && body[i] != 3 {
					t.Fatalf("n=%x: start-code-like bytes at %d: % x", n, i, body)
				}
			}
			r := unescape(body)
			if r[0] != 5 || r[1] != 25 || !bytes.Equal(r[2:18], tagUUID[:]) {
				t.Fatalf("n=%x: bad header % x", n, r)
			}
			got := uint32(r[18])<<24 | uint32(r[19])<<16 | uint32(r[20])<<8 | uint32(r[21])
			refs := uint32(r[22])<<24 | uint32(r[23])<<16 | uint32(r[24])<<8 | uint32(r[25])
			if got != n || refs != ^n || r[26] != tagAck|tagRefresh || r[27] != 0x80 {
				t.Errorf("n=%x: read back %x refs %x flags %d trailing %x", n, got, refs, r[26], r[27])
			}
		}
	}
}
