package server

import "encoding/binary"

// Every WebRTC frame carries a small tag the viewer's direct-video path reads: a frame number
// (so a lost frame shows as a gap, and nothing after it is decoded until the loss is
// repaired) and the frame's flags. It is an SEI message ("user data unregistered"), which
// every decoder skips.
//
//	payload: [16-byte tagUUID][u32 frame number][u32 reference frames so far][u8 flags]
//
// The second count includes this frame if others refer to it. A frame is decodable after a
// gap if no reference frame was in it: its count (less itself) equals the last one decoded.
const (
	tagAck     = 1 // has an LTR token: acknowledge it once decoded (lack)
	tagRefresh = 2 // repairs a loss: decoding may resume here
	tagNoRef   = 4 // no other frame refers to it: losing it needs no repair
)

var tagUUID = [16]byte{0x74, 0x61, 0x69, 0x6c, 0x72, 0x65, 0x61, 0x63, 0x68, 0x2d, 0x66, 0x72, 0x61, 0x6d, 0x65, 0x31} // "tailreach-frame1"

// frameTag is the SEI NAL unit (without a start code) for frame n. For HEVC, tid1 is the
// second NAL header byte of the frame's own slices: an SEI carries its frame's temporal id.
func frameTag(hevc bool, tid1 byte, n, refs uint32, flags byte) []byte {
	var rbsp []byte
	rbsp = append(rbsp, 5, 25) // payloadType 5 (user data unregistered), payloadSize
	rbsp = append(rbsp, tagUUID[:]...)
	rbsp = binary.BigEndian.AppendUint32(rbsp, n)
	rbsp = binary.BigEndian.AppendUint32(rbsp, refs)
	rbsp = append(rbsp, flags, 0x80) // rbsp_trailing_bits
	nal := []byte{6}                 // H.264 SEI
	if hevc {
		nal = []byte{39 << 1, max(1, tid1&7)} // HEVC prefix SEI, layer 0, the frame's temporal id (+1)
	}
	return appendEscaped(nal, rbsp)
}

// With still tiles on (?tiles=1, tiles.go), a frame also carries which screen cells changed
// since the frame before it, in a second SEI message in front of the tag:
//
//	payload: [16-byte tilesUUID][u32 capture number][u8 columns][u8 rows][one bit per cell, row by row]
//
// The viewer drops any lossless tile of a cell a newer capture changed, before that
// frame is shown: a still tile can never stay over moving content.
var tilesUUID = [16]byte{0x74, 0x61, 0x69, 0x6c, 0x72, 0x65, 0x61, 0x63, 0x68, 0x2d, 0x74, 0x69, 0x6c, 0x65, 0x73, 0x31} // "tailreach-tiles1"

// maxTileNote is the most a note's payload (after the UUID) may hold: 16x16 cells.
const maxTileNote = 4 + 2 + 32

// tilesTag is the SEI NAL unit (without a start code) carrying a frame's changed cells.
// note is [u32 capture number][u8 columns][u8 rows][bits], as the helper sent it.
func tilesTag(hevc bool, tid1 byte, note []byte) []byte {
	var rbsp []byte
	rbsp = append(rbsp, 5, byte(16+len(note)))
	rbsp = append(rbsp, tilesUUID[:]...)
	rbsp = append(rbsp, note...)
	rbsp = append(rbsp, 0x80)
	nal := []byte{6}
	if hevc {
		nal = []byte{39 << 1, max(1, tid1&7)}
	}
	return appendEscaped(nal, rbsp)
}

// validTileNote checks a helper's note: a whole bitmap for its grid, no bigger than 16x16.
func validTileNote(note []byte) bool {
	if len(note) < 6 || len(note) > maxTileNote {
		return false
	}
	cols, rows := int(note[4]), int(note[5])
	return cols > 0 && rows > 0 && cols <= 16 && rows <= 16 && len(note) == 6+(cols*rows+7)/8
}

// appendEscaped appends an RBSP with emulation prevention: a 3 after any two zero bytes
// that are followed by a byte of 3 or less, so the payload never looks like a start code.
func appendEscaped(dst, rbsp []byte) []byte {
	zeros := 0
	for _, b := range rbsp {
		if zeros >= 2 && b <= 3 {
			dst = append(dst, 3)
			zeros = 0
		}
		dst = append(dst, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return dst
}

// hevcTid1 is the second header byte of the first NAL unit in length-prefixed (AVCC) data:
// for a slice, layer 0 and its temporal id plus one.
func hevcTid1(avcc []byte) byte {
	if len(avcc) < 6 {
		return 1
	}
	return avcc[5]
}
