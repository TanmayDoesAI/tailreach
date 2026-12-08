package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	vd "github.com/go-macos/virtualdisplay"
)

// Extended display: a virtual monitor the Mac treats like a real second screen, sized to
// the viewing browser. It is only ever an EXTRA screen: the Mac's own display stays the
// main one (nothing here moves the menu bar or the Dock, or the Mac's own displays).
// (The one display that is ever main is the headless display, headless.go: only on a Mac
// with no display at all, where macOS makes the only display the main one by itself.) The
// one arrangement change is putting the extended display back where it was last left
// (vdisplay_place_darwin.go). The
// capture helper already lists every display and streams the one the viewer picks, so all
// this adds is creating and removing the display.
//
// The display lives in a small CHILD PROCESS (`tailreach vdisplay`, below), because the
// API behind it is private: if a macOS update changes it, the crash is in the child, not
// in the login item that all remote access goes through. The child runs in the GUI session
// (it is started by the login item, which creating a display needs), and ends when its
// stdin closes, so it can never outlive this process. A process exit also always removes
// the display, whatever state it is in.
// Not in the capture helper: that one exits a minute after the last viewer leaves, which
// would drag the windows back to the built-in screen.

const (
	extName = "Extended display" // stable: macOS remembers arrangement per name and size
	extIdle = 5 * time.Minute    // close a display this long after its device's last stream ends
	extMax  = 2                  // extended displays open at once (one per device)
)

// One extended display per device (the viewer that asked for it), each in its own CHILD
// process and its own slot. A device keeps its slot from one time to the next (remembered
// in the state dir), and the slot names the display: "Extended display", "Extended
// display 2". So macOS, which remembers arrangements by name and size, and the side it is
// put back on (vdisplay_place_darwin.go) are each device's own.
type extDisplay struct {
	owner    string
	slot     int
	cmd      *exec.Cmd // the child that owns the display
	stdin    io.WriteCloser
	done     chan struct{} // closed when the child has exited
	id       uint32
	size     extSize // as asked for, so a Retina ask that came up 1x isn't reopened each time
	retina   bool    // it really came up in a Retina mode
	hz       float64 // the rate it's streamed at (the display itself runs at 60 Hz)
	idleT    *time.Timer
	openedAt time.Time
}

var ext struct {
	mu      sync.Mutex
	open    map[int]*extDisplay // by slot
	viewers map[string]int      // streams open right now, by device
}

var extFlight atomic.Bool // an extend is being handled: others are turned away, not queued

// extSlotName is what macOS (and the viewer, to find its own) calls slot n's display.
func extSlotName(slot int) string {
	if slot <= 1 {
		return extName
	}
	return fmt.Sprintf("%s %d", extName, slot)
}

// extOf is the display open for this device, or nil. Called with ext.mu held.
func extOf(owner string) *extDisplay {
	for _, d := range ext.open {
		if d.owner == owner {
			return d
		}
	}
	return nil
}

// A display nobody is looking at still costs the Mac window-server work, so it closes by
// itself a few minutes after its device's last stream ends (long enough to ride out
// reconnects: a phone locked, a 5G drop). Until then the windows stay on it.
func extViewerJoined(owner string) {
	ext.mu.Lock()
	defer ext.mu.Unlock()
	if ext.viewers == nil {
		ext.viewers = map[string]int{}
	}
	ext.viewers[owner]++
	if d := extOf(owner); d != nil && d.idleT != nil {
		d.idleT.Stop()
		d.idleT = nil
	}
}

func extViewerLeft(owner string) {
	ext.mu.Lock()
	defer ext.mu.Unlock()
	ext.viewers[owner]--
	if ext.viewers[owner] <= 0 {
		delete(ext.viewers, owner)
		if d := extOf(owner); d != nil {
			armIdleLocked(d)
		}
	}
}

// armIdleLocked closes d after extIdle with no stream from its device.
func armIdleLocked(d *extDisplay) {
	if d.idleT != nil {
		d.idleT.Stop()
	}
	d.idleT = time.AfterFunc(extIdle, func() {
		ext.mu.Lock()
		defer ext.mu.Unlock()
		if ext.viewers[d.owner] == 0 && ext.open[d.slot] == d {
			log.Printf("extended display %d: no viewer for %s, closing it", d.id, extIdle)
			closeExtLocked(d)
		}
	})
}

func clampU(v, lo, hi uint32) uint32 { return min(max(v, lo), hi) }

// extSize is the display to open: w x h pixels, and with hidpi half that in points at a
// backing scale of 2 (Retina: sharp, with normal-sized text).
type extSize struct {
	w, h  uint32
	hidpi bool
}

// Bounds. Few distinct sizes: every new one leaves a colour profile file behind in the
// system folder (the package docs say so). A Retina display is 480 x 320 to 1920 x 1200
// points (so at most 3840 x 2400 pixels: a 16" MacBook's screen fits).
const (
	ext1xMinW, ext1xMinH, ext1xMaxW, ext1xMaxH = 640, 480, 3840, 2160 // pixels
	ext2xMinW, ext2xMinH, ext2xMaxW, ext2xMaxH = 480, 320, 1920, 1200 // points
	extRetinaDPR                               = 1.5                  // from this pixel ratio up, Retina
)

// extSizeFor turns the viewer's ask into a bounded display size. cw x ch is its screen in
// CSS pixels and dpr its device pixel ratio; without them (an older viewer) w x h is the
// 1x pixel size it wants.
// retinaExtended is off: offered the Retina modes, macOS (26) starts the display in the
// low-resolution mode of the same point size instead (1280x800 points at 1280x800 pixels
// for a 2560x1600 ask), which virtualdisplay rightly refuses, so a Retina viewer would just
// wait through two failed displays before getting the 1x one. Getting Retina needs the mode
// set after opening, which virtualdisplay never does (see the extended-display invariant).
const retinaExtended = false

func extSizeFor(w, h, cw, ch, dpr float64) extSize {
	px := func(v float64) uint32 { return uint32(min(max(math.Round(v), 0), 1<<16)) }
	if retinaExtended && cw > 0 && ch > 0 && dpr >= extRetinaDPR && dpr <= 8 {
		// Shrunk to fit keeping its shape (clicks are mapped by fraction of the screen, so
		// a stretched desktop would feel off), even sizes. The pixel size is twice the
		// points: that's the Retina mode virtualdisplay advertises for a HiDPI display.
		f := min(1, ext2xMaxW/cw, ext2xMaxH/ch)
		pw := clampU(px(cw*f), ext2xMinW, ext2xMaxW) &^ 1
		ph := clampU(px(ch*f), ext2xMinH, ext2xMaxH) &^ 1
		return extSize{2 * pw, 2 * ph, true}
	}
	if cw > 0 && ch > 0 && dpr > 0 && dpr <= 8 {
		w, h = cw*dpr, ch*dpr
	}
	return extSize{clampU(px(w), ext1xMinW, ext1xMaxW) &^ 1, clampU(px(h), ext1xMinH, ext1xMaxH) &^ 1, false}
}

// extSameSize: close enough to the open display's size that a reconnect keeps it. The
// browser's screen can measure a little differently from one connection to the next (a
// toolbar, the keyboard); a new size would be a new display, and the windows would move.
func extSameSize(open, ask extSize) bool {
	near := func(a, b uint32) bool { return float64(a) >= float64(b)*0.88 && float64(a) <= float64(b)*1.12 }
	return open.hidpi == ask.hidpi && near(ask.w, open.w) && near(ask.h, open.h)
}

// extendDisplay creates owner's virtual display (or reuses the one it has open, if the size
// is about the same) and returns its display ID, and whether it came up Retina.
func extendDisplay(owner string, size extSize, hz float64) (uint32, bool, error) {
	if !extFlight.CompareAndSwap(false, true) {
		return 0, false, fmt.Errorf("busy: try again in a moment")
	}
	defer extFlight.Store(false)
	// The refresh rate is either 30 or 60.
	if hz < 45 {
		hz = 30
	} else {
		hz = 60
	}
	if err := vdDisabled(); err != nil {
		return 0, false, err
	}

	ext.mu.Lock()
	defer ext.mu.Unlock()
	// The display itself always runs at 60 Hz; hz is the frame rate it is streamed at. So a
	// new rate only restarts the capture (the viewer does that), and the display, with the
	// windows on it, stays where it is. A new size or Retina-ness is a new display (closed
	// and opened again), never a mode change.
	d := extOf(owner)
	if d != nil && extSameSize(d.size, size) {
		if d.size != size {
			dlog("extended display %d: kept at %dx%d for a %dx%d ask", d.id, d.size.w, d.size.h, size.w, size.h)
		}
		if d.hz != hz {
			log.Printf("extended display %d: streaming at %.0f fps", d.id, hz)
		}
		d.hz = hz
		return d.id, d.retina, nil
	}
	if d != nil && time.Since(d.openedAt) < 2*time.Second {
		return 0, false, fmt.Errorf("changed too fast: try again in a moment")
	}
	slot := 0
	if d != nil {
		slot = d.slot
		closeExtLocked(d)
	} else if slot = extSlotFor(owner); slot == 0 {
		return 0, false, fmt.Errorf("%d extended displays are open already", extMax)
	}
	d, err := startChildLocked(owner, slot, size, hz)
	if err != nil {
		return 0, false, err
	}
	if ext.viewers[owner] == 0 {
		armIdleLocked(d) // opened for a stream that has already ended
	}
	return d.id, d.retina, nil
}

const slotsFile = "vdisplay.slots.json" // device → slot, so each keeps its own arrangement

// extSlotFor picks owner's slot: the one it had last time if free, else the first free
// one (and remembers it), or 0 if all are in use. Called with ext.mu held.
func extSlotFor(owner string) int {
	slots := map[string]int{}
	if b, err := os.ReadFile(vdFile(slotsFile)); err == nil {
		json.Unmarshal(b, &slots)
	}
	slot := 0
	if s := slots[owner]; s >= 1 && s <= extMax && ext.open[s] == nil {
		slot = s
	}
	for s := 1; slot == 0 && s <= extMax; s++ {
		if ext.open[s] == nil {
			slot = s
		}
	}
	if slot != 0 && slots[owner] != slot {
		slots[owner] = slot
		if len(slots) > 32 { // devices come and go: keep this file small
			for k := range slots {
				if k != owner {
					delete(slots, k)
					break
				}
			}
		}
		if b, err := json.Marshal(slots); err == nil {
			os.MkdirAll(DefaultStateDir(), 0o700)
			os.WriteFile(vdFile(slotsFile), b, 0o600)
		}
	}
	return slot
}

func startChildLocked(owner string, slot int, size extSize, hz float64) (*extDisplay, error) {
	args := []string{"vdisplay", "-w", strconv.Itoa(int(size.w)), "-h", strconv.Itoa(int(size.h)), "-hz", "60", "-slot", strconv.Itoa(slot)}
	if size.hidpi {
		args = append(args, "-hidpi")
	}
	c, err := spawnVDisplay(args)
	if err != nil {
		return nil, err
	}
	r := c.reply
	d := &extDisplay{owner: owner, slot: slot, cmd: c.cmd, stdin: c.stdin, done: c.done,
		id: r.ID, size: size, retina: r.Retina, hz: hz, openedAt: time.Now()}
	if ext.open == nil {
		ext.open = map[int]*extDisplay{}
	}
	ext.open[slot] = d
	switch {
	case r.Retina:
		log.Printf("extended display %d (slot %d) opened: %dx%d points, Retina (%dx%d pixels), streamed at %.0f fps", r.ID, slot, size.w/2, size.h/2, size.w, size.h, hz)
	case size.hidpi:
		log.Printf("extended display %d (slot %d) opened: %dx%d, 1x (macOS didn't start it Retina), streamed at %.0f fps", r.ID, slot, size.w, size.h, hz)
	default:
		log.Printf("extended display %d (slot %d) opened: %dx%d, streamed at %.0f fps", r.ID, slot, size.w, size.h, hz)
	}
	go func() { // the display vanishing on its own (the child died): forget it
		<-d.done
		ext.mu.Lock()
		defer ext.mu.Unlock()
		if ext.open[slot] == d {
			log.Printf("extended display %d ended on its own", r.ID)
			delete(ext.open, slot)
			if d.idleT != nil {
				d.idleT.Stop()
			}
		}
	}()
	return d, nil
}

// vdChild is a running `tailreach vdisplay` whose display is up.
type vdChild struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{} // closed when it has exited
	reply vdReply
}

type vdReply struct {
	ID     uint32 `json:"id"`
	Retina bool   `json:"retina"`
	Error  string `json:"error"`
}

// spawnVDisplay starts a display child with args and waits for its display to be up.
// A child that dies without a word crashed in the private API: the feature is turned off.
func spawnVDisplay(args []string) (vdChild, error) {
	exe, err := os.Executable()
	if err != nil {
		return vdChild{}, err
	}
	cmd := exec.Command(exe, args...)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return vdChild{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return vdChild{}, err
	}
	if err := cmd.Start(); err != nil {
		return vdChild{}, err
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()

	first := make(chan vdReply, 1)
	go func() {
		var r vdReply
		if line, err := bufio.NewReader(stdout).ReadBytes('\n'); err == nil {
			json.Unmarshal(line, &r)
		}
		first <- r
	}()
	var r vdReply
	select {
	case r = <-first:
	case <-time.After(15 * time.Second):
		stdin.Close()
		cmd.Process.Kill()
		<-done
		return vdChild{}, fmt.Errorf("the Mac didn't create the display in time")
	}
	if r.ID == 0 {
		stdin.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			cmd.Process.Kill()
			<-done
		}
		if r.Error != "" {
			return vdChild{}, fmt.Errorf("%s", r.Error)
		}
		// The child ended without a word: it crashed inside the macOS display API. Keep the
		// feature off (the rest of tailreach is unaffected) until the file is deleted.
		os.MkdirAll(DefaultStateDir(), 0o700)
		os.WriteFile(vdFile("vdisplay.disabled"), []byte(time.Now().Format(time.RFC3339)+"\n"), 0o600)
		log.Printf("extended display: the display process crashed; feature turned off")
		return vdChild{}, vdDisabled()
	}
	return vdChild{cmd, stdin, done, r}, nil
}

// stop ends the child, whose exit removes the display (killed if it doesn't leave in a
// few seconds: that removes it as well), and waits for macOS to stop listing it.
func (c vdChild) stop(id uint32) error {
	c.stdin.Close()
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
		c.cmd.Process.Kill()
		<-c.done
	}
	return vd.WaitGone(3*time.Second, id)
}

// closeExtended closes owner's display, if it has one.
func closeExtended(owner string) error {
	ext.mu.Lock()
	defer ext.mu.Unlock()
	if d := extOf(owner); d != nil {
		return closeExtLocked(d)
	}
	return nil
}

// closeExtendedExcept closes every display but those of these devices (whose second
// screens are still in use), and returns the first error.
func closeExtendedExcept(keep ...string) error {
	ext.mu.Lock()
	defer ext.mu.Unlock()
	var first error
	for _, d := range ext.open {
		if slices.Contains(keep, d.owner) {
			continue
		}
		if err := closeExtLocked(d); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// closeAllExtended closes every extended display (Stop or Pause on the Mac).
func closeAllExtended() error { return closeExtendedExcept() }

// closeExtLocked ends d's child, whose exit removes the display. If it doesn't leave in a
// few seconds it is killed (that removes the display as well).
func closeExtLocked(d *extDisplay) error {
	if ext.open[d.slot] != d {
		return nil
	}
	delete(ext.open, d.slot)
	if d.idleT != nil {
		d.idleT.Stop()
		d.idleT = nil
	}
	if err := (vdChild{d.cmd, d.stdin, d.done, vdReply{}}).stop(d.id); err != nil {
		log.Printf("extended display %d is still listed after its process ended (%v)", d.id, err)
		return fmt.Errorf("macOS still lists the extended display")
	}
	log.Printf("extended display %d closed", d.id)
	return nil
}

// extendedByID is the frame rate an open extended display is streamed at, if id is one.
func extendedByID(id uint32) (hz float64, ok bool) {
	ext.mu.Lock()
	defer ext.mu.Unlock()
	for _, d := range ext.open {
		if d.id == id {
			return d.hz, true
		}
	}
	return 0, false
}

// extendedFor is owner's open display's ID, if it has one.
func extendedFor(owner string) (uint32, bool) {
	ext.mu.Lock()
	defer ext.mu.Unlock()
	if d := extOf(owner); d != nil {
		return d.id, true
	}
	return 0, false
}

// extNameFor is what macOS calls owner's open display ("" if it has none).
func extNameFor(owner string) string {
	ext.mu.Lock()
	defer ext.mu.Unlock()
	if d := extOf(owner); d != nil {
		return extSlotName(d.slot)
	}
	return ""
}

// extendedOpen reports whether any extended display exists right now.
func extendedOpen() bool {
	ext.mu.Lock()
	defer ext.mu.Unlock()
	return len(ext.open) > 0
}

// extSlotsFree says whether another device could open a display now.
func extSlotsFree() bool {
	ext.mu.Lock()
	defer ext.mu.Unlock()
	return len(ext.open) < extMax && vdDisabled() == nil
}

// extMaxBitrate: what desktop content needs. The relay's per-packet work grows with the
// bitrate, so the extended display doesn't get the 20-40 Mbit/s ceiling of "Crisp".
func extMaxBitrate(hz float64) int64 {
	if hz <= 30 {
		return 10_000_000
	}
	return 16_000_000
}

// ---------- the child: `tailreach vdisplay -w W -h H -hz HZ [-hidpi]` ----------

func vdFile(name string) string { return filepath.Join(DefaultStateDir(), name) }

// vdDisabled says why the feature is off after a crash of the display process.
func vdDisabled() error {
	if _, err := os.Stat(vdFile("vdisplay.disabled")); err == nil {
		return fmt.Errorf("the extended display was turned off after a crash in the macOS display API; delete %s to try again", vdFile("vdisplay.disabled"))
	}
	return nil
}

// vdisplayChild owns one virtual display until its stdin closes (the parent asked, or died).
// It prints one JSON line: {"id":N,"retina":B} once the display is up, or {"error":"..."}.
func VDisplayChild(args []string) int {
	fs := flag.NewFlagSet("vdisplay", flag.ContinueOnError)
	w := fs.Uint("w", 1920, "width in pixels")
	h := fs.Uint("h", 1080, "height in pixels")
	hz := fs.Uint("hz", 30, "refresh rate")
	hidpi := fs.Bool("hidpi", false, "Retina: half the pixel size in points")
	slot := fs.Int("slot", 1, "which extended display (its name, and where it was left)")
	headlessFlag := fs.Bool("headless", false, "the Mac's only display (headless.go): its own name, and never moved")
	if fs.Parse(args) != nil {
		return 2
	}
	out := json.NewEncoder(os.Stdout)
	fail := func(err error) int { out.Encode(map[string]any{"error": err.Error()}); return 1 }
	if err := vd.Available(); err != nil {
		return fail(fmt.Errorf("virtual displays aren't available here: %w", err))
	}
	name := extSlotName(*slot)
	place := func(id uint32, remember bool) {
		switch {
		case *headlessFlag: // the only display: nothing to be placed next to
		case remember:
			rememberPlace(id, *slot)
		default:
			restorePlace(id, *slot)
		}
	}
	if *headlessFlag {
		name = headlessName
	}
	d, err := vd.Open(extSpecFor(name, uint32(*w), uint32(*h), float64(*hz), *hidpi))
	if err != nil && *hidpi && (errors.Is(err, vd.ErrWrongMode) || errors.Is(err, vd.ErrRejected)) {
		// A 1x display of the same pixels is what the viewer got before Retina.
		log.Printf("extended display: Retina refused (%v), opening it 1x", err)
		d, err = vd.Open(extSpecFor(name, uint32(*w), uint32(*h), float64(*hz), false))
	}
	if err != nil {
		return fail(err)
	}
	place(d.ID(), false)
	out.Encode(map[string]any{"id": d.ID(), "retina": d.ActiveMode().HiDPI()})
	// Note where it is every few seconds (and last thing), so a move is kept even if
	// tailreach is restarted while it's open.
	stop := make(chan struct{})
	go func() {
		for t := time.NewTicker(5 * time.Second); ; {
			select {
			case <-stop:
				return
			case <-t.C:
				place(d.ID(), true)
			}
		}
	}()
	io.Copy(io.Discard, os.Stdin) // returns when the parent closes it, or exits
	close(stop)
	place(d.ID(), true)
	d.Close()
	return 0
}

// Retina is asked for, not switched into: virtualdisplay never changes a display's mode
// (that would stop it closing), and with HiDPI it only advertises the Retina modes, half
// the pixels in points. Which mode a new display starts in is macOS's pick, made as for a
// plugged-in monitor, from the physical size it reports: so a Retina display says it is as
// dense as a Retina MacBook. A product ID of its own keeps it apart from the 1x display of
// the same pixel size, whose remembered 1x mode macOS would otherwise bring back.
const (
	extRetinaProduct = vd.DefaultProductID + 1
	extRetinaPPI     = 220 // pixels per inch, about a Retina MacBook's
)

func extSpecFor(name string, w, h uint32, hz float64, hidpi bool) vd.Spec {
	s := vd.Spec{Name: name, Width: w, Height: h, RefreshRate: hz}
	if hidpi {
		s.HiDPI = true
		s.ProductID = extRetinaProduct
		s.SizeMM = vd.Size{Width: float64(w) * 25.4 / extRetinaPPI, Height: float64(h) * 25.4 / extRetinaPPI}
	}
	return s
}
