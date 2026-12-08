package server

import (
	"fmt"
	"sync"

	"github.com/ebitengine/purego"
)

var cgOnline struct {
	once sync.Once
	err  error
	list func(max uint32, ids *uint32, n *uint32) int32
}

// onlineDisplays lists every display connected to the Mac, asleep or mirrored ones too
// (the active list leaves out a display that is only asleep, which is no headless Mac).
func onlineDisplays() ([]uint32, error) {
	cgOnline.once.Do(func() {
		cg, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			cgOnline.err = err
			return
		}
		purego.RegisterLibFunc(&cgOnline.list, cg, "CGGetOnlineDisplayList")
	})
	if cgOnline.err != nil {
		return nil, cgOnline.err
	}
	ids := make([]uint32, 32)
	var n uint32
	if e := cgOnline.list(uint32(len(ids)), &ids[0], &n); e != 0 {
		return nil, fmt.Errorf("CGGetOnlineDisplayList: CGError %d", e)
	}
	return ids[:min(n, uint32(len(ids)))], nil
}
