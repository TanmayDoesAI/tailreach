package server

import (
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func TestHeadlessSize(t *testing.T) {
	for _, c := range []struct {
		cw, ch float64
		want   extSize
	}{
		{1512, 982, extSize{1512, 982, false}},   // a MacBook's screen, as points
		{982, 1512, extSize{1512, 982, false}},   // portrait: the desktop is landscape anyway
		{393, 852, extSize{1920, 1080, false}},   // a phone first: not a cramped desktop for everyone
		{0, 0, extSize{1920, 1080, false}},       // an older viewer
		{6000, 3000, extSize{3840, 2160, false}}, // bounded
		{1367, 769, extSize{1366, 768, false}},   // even sizes
	} {
		if got := headlessSize(c.cw, c.ch); got != c.want {
			t.Errorf("%vx%v: %v, want %v", c.cw, c.ch, got, c.want)
		}
	}
}

// A fake display child: `cat` lives until its stdin closes, like `tailreach vdisplay`.
func fakeChild(t *testing.T, id uint32) vdChild {
	cmd := exec.Command("cat")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	return vdChild{cmd, in, done, vdReply{ID: id}}
}

func TestEnsureHeadless(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	online, spawn := displaysOnline, spawnHeadless
	t.Cleanup(func() {
		displaysOnline, spawnHeadless = online, spawn
		headless.mu.Lock()
		closeHeadlessLocked("test over")
		headless.failedAt = time.Time{}
		headless.mu.Unlock()
	})
	var shown []uint32
	displaysOnline = func() ([]uint32, error) { return shown, nil }
	var spawned []extSize
	var last vdChild
	spawnHeadless = func(s extSize) (vdChild, error) {
		spawned = append(spawned, s)
		last = fakeChild(t, 0x7ffff001)
		return last, nil
	}

	shown = []uint32{1} // a Mac with its own display: nothing opened
	ensureHeadless(1512, 982)
	if len(spawned) != 0 {
		t.Fatal("opened a headless display on a Mac with a display")
	}
	shown = nil // no display at all: one, sized for the viewer
	ensureHeadless(1512, 982)
	if len(spawned) != 1 || spawned[0] != (extSize{1512, 982, false}) {
		t.Fatalf("spawned %v", spawned)
	}
	if id, ok := headlessOpen(); !ok || id != 0x7ffff001 {
		t.Fatal("not recorded as open")
	}
	shown = []uint32{0x7ffff001} // only ours listed: kept, not reopened for another viewer
	ensureHeadless(2560, 1440)
	if len(spawned) != 1 {
		t.Fatal("reopened for a second viewer")
	}
	shown = []uint32{0x7ffff001, 2} // a monitor plugged in: ours closes
	ensureHeadless(1512, 982)
	if _, ok := headlessOpen(); ok {
		t.Fatal("still open with a display of the Mac's own")
	}
	select {
	case <-last.done:
	case <-time.After(3 * time.Second):
		t.Fatal("child not ended")
	}
}
