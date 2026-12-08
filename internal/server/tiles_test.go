package server

import (
	"bytes"
	"testing"
)

func TestTilesTag(t *testing.T) {
	for _, hevc := range []bool{false, true} {
		// 10x7 cells (2560x1664 in 256-pixel cells): 9 bytes of bits, some zero runs.
		note := []byte{0, 0, 0, 1, 10, 7, 0, 0, 0, 0x80, 0, 0, 1, 0, 3}
		if !validTileNote(note) {
			t.Fatal("note rejected")
		}
		nal := tilesTag(hevc, 1, note)
		hdr := 1
		if hevc {
			hdr = 2
		}
		body := nal[hdr:]
		for i := 2; i < len(body); i++ {
			if body[i-2] == 0 && body[i-1] == 0 && body[i] < 3 {
				t.Fatalf("start-code-like bytes at %d: % x", i, body)
			}
		}
		r := unescape(body)
		if r[0] != 5 || int(r[1]) != 16+len(note) || !bytes.Equal(r[2:18], tilesUUID[:]) {
			t.Fatalf("bad header % x", r)
		}
		if !bytes.Equal(r[18:18+len(note)], note) || r[18+len(note)] != 0x80 {
			t.Fatalf("payload % x", r[18:])
		}
	}
}

func TestValidTileNote(t *testing.T) {
	for _, c := range []struct {
		note []byte
		ok   bool
	}{
		{nil, false},
		{[]byte{0, 0, 0, 1, 1, 1, 1}, true},
		{[]byte{0, 0, 0, 1, 1, 1}, false},           // no bits
		{[]byte{0, 0, 0, 1, 0, 1, 1}, false},        // no columns
		{[]byte{0, 0, 0, 1, 17, 1, 1, 1, 1}, false}, // too many columns
		{append([]byte{0, 0, 0, 1, 16, 16}, make([]byte, 32)...), true},
		{append([]byte{0, 0, 0, 1, 16, 16}, make([]byte, 31)...), false},
	} {
		if validTileNote(c.note) != c.ok {
			t.Errorf("% x: want %v", c.note, c.ok)
		}
	}
}

func TestTileCredit(t *testing.T) {
	const rate = 8_000_000
	if c := tileCredit(rate, 0, 20, 0, 250); c != rate*6/10/8/4 {
		t.Errorf("still screen: %d", c)
	}
	if c := tileCredit(rate, rate, 20, 0, 250); c != int(rate*0.15/8/4) {
		t.Errorf("busy video: %d", c)
	}
	if tileCredit(rate, 0, 150, 0, 250) != 0 {
		t.Error("credit with a queue")
	}
	if tileCredit(rate, 0, 0, tilesBufferedMax, 250) != 0 {
		t.Error("credit with the channel backed up")
	}
}
