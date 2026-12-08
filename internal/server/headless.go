package server

import (
	"log"
	"math"
	"runtime"
	"strconv"
	"sync"
	"time"
)

// Headless display: a Mac with no display of its own (a Mac mini in a data center, no
// monitor and no dummy plug) has nothing to capture. When a viewer starts on such a Mac,
// tailreach opens a virtual display sized to it, in a child process like the extended
// display's (vdisplay.go). Being the only display, macOS makes it the main one by itself,
// with the menu bar and the Dock; tailreach moves nothing. It stays while tailreach runs
// (closing it would leave the windows nowhere), and closes as soon as the Mac has a
// display of its own again (a monitor or a dummy plug), which takes the windows back.
//
// It is 1x, at the viewer's screen size in points, so text is the size it is on the
// viewer's own screen. Retina would need a mode change after opening, which virtualdisplay
// deliberately never does (a changed display can't be removed until its process exits).

const (
	headlessName  = "Headless display" // what macOS calls it, and remembers its windows by
	headlessRetry = time.Minute        // after a failed open, don't try again sooner
	headlessCheck = 30 * time.Second   // while open: has the Mac got a display of its own?
)

var headless struct {
	mu       sync.Mutex
	c        *vdChild
	id       uint32
	size     extSize
	failedAt time.Time
}

// Seams for tests.
var (
	displaysOnline = onlineDisplays
	spawnHeadless  = func(size extSize) (vdChild, error) {
		return spawnVDisplay([]string{"vdisplay", "-headless", "-w", strconv.Itoa(int(size.w)), "-h", strconv.Itoa(int(size.h)), "-hz", "60"})
	}
)

// headlessSize is the display for a viewer whose screen is cw x ch CSS pixels: that many
// points, landscape (a Mac's desktop is). A phone's screen would make a cramped desktop
// for everyone after it, so small screens get 1920x1080, as does an older viewer that
// doesn't say.
func headlessSize(cw, ch float64) extSize {
	w, h := math.Max(cw, ch), math.Min(cw, ch)
	if w < 1024 || h < 600 || w > 1<<15 {
		w, h = 1920, 1080
	}
	px := func(v float64) uint32 { return uint32(math.Round(v)) }
	return extSize{clampU(px(w), ext1xMinW, ext1xMaxW) &^ 1, clampU(px(h), ext1xMinH, ext1xMaxH) &^ 1, false}
}

// ownDisplays are the displays tailreach made (extended displays, and the headless one
// when ok). Called with headless.mu held.
func ownDisplaysLocked() map[uint32]bool {
	own := map[uint32]bool{}
	ext.mu.Lock()
	for _, d := range ext.open {
		own[d.id] = true
	}
	ext.mu.Unlock()
	if headless.c != nil {
		own[headless.id] = true
	}
	return own
}

// macHasDisplayLocked: does the Mac have a display tailreach didn't make? ok is false when
// it can't tell (then nothing is opened or closed).
func macHasDisplayLocked() (has, ok bool) {
	list, err := displaysOnline()
	if err != nil {
		return false, false
	}
	own := ownDisplaysLocked()
	for _, id := range list {
		if !own[id] {
			return true, true
		}
	}
	return false, true
}

// ensureHeadless runs before a stream starts on the main display: on a Mac with no display
// of its own it opens the headless display (sized for this viewer), and on one that has
// got one back it closes it.
func ensureHeadless(cw, ch float64) {
	if runtime.GOOS != "darwin" {
		return
	}
	headless.mu.Lock()
	defer headless.mu.Unlock()
	has, ok := macHasDisplayLocked()
	switch {
	case !ok:
		return
	case has:
		closeHeadlessLocked("the Mac has a display of its own")
		return
	case headless.c != nil:
		return // up already: keep its size (a new one would move every window)
	case vdDisabled() != nil, time.Since(headless.failedAt) < headlessRetry:
		return
	}
	size := headlessSize(cw, ch)
	c, err := spawnHeadless(size)
	if err != nil {
		headless.failedAt = time.Now()
		log.Printf("headless display: couldn't open one (%v); the Mac has no display to show", err)
		return
	}
	headless.c, headless.id, headless.size = &c, c.reply.ID, size
	log.Printf("headless display %d opened: %dx%d (the Mac has no display of its own)", c.reply.ID, size.w, size.h)
	go headlessWatch(&c)
}

// headlessWatch closes the headless display once the Mac has a display of its own, and
// forgets it if its process ends by itself.
func headlessWatch(c *vdChild) {
	t := time.NewTicker(headlessCheck)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			headless.mu.Lock()
			if headless.c == c {
				log.Printf("headless display %d ended on its own", headless.id)
				headless.c = nil
			}
			headless.mu.Unlock()
			return
		case <-t.C:
		}
		headless.mu.Lock()
		if headless.c != c {
			headless.mu.Unlock()
			return
		}
		if has, ok := macHasDisplayLocked(); ok && has {
			closeHeadlessLocked("a display was connected")
		}
		headless.mu.Unlock()
	}
}

func closeHeadlessLocked(why string) {
	if headless.c == nil {
		return
	}
	c, id := headless.c, headless.id
	headless.c = nil
	if err := c.stop(id); err != nil {
		log.Printf("headless display %d: still listed after its process ended (%v)", id, err)
		return
	}
	log.Printf("headless display %d closed: %s", id, why)
}

// headlessOpen is the headless display's ID, if it is up.
func headlessOpen() (uint32, bool) {
	headless.mu.Lock()
	defer headless.mu.Unlock()
	return headless.id, headless.c != nil
}
