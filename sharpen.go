package main

// Sharpen when still: while things move, the picture may go out coarse
// (fewer colours, or 1×); once it's quiet, the coarse parts go again, finer,
// in steps small enough that the next click or key isn't held up long. The
// rules follow Echo's (github.com/theiskaa/echo, MIT).

import (
	"bytes"
	"time"
)

const (
	fineBits    = 5                      // the colour depth a still picture ends at
	smallChange = 8                      // tiles: a typed letter, a cursor
	stillFor    = 300 * time.Millisecond // quiet this long before sharpening
	calmFor     = time.Second            // no big change this long before going back to 2×
	stepBytes   = 24 << 10               // about how much one colour step sends
	swapBudget  = 0.7                    // seconds the link may take over a 2× picture
	rateLasts   = 30 * time.Second       // how long a measured link speed is believed
)

type sharpening struct {
	density int    // what was asked for, to go back to
	oneX    bool   // the pane reports device pixels, so 1× is already sharp
	rough   []bool // tiles last drawn with fewer than fineBits
	wasSlow bool   // drawing has been too slow for 2× before

	lastChange, lastBig time.Time

	// The link's speed, in bytes a second, from the last write that had to
	// wait for it, and the size of the last whole picture at its density.
	rate      float64
	rateAt    time.Time
	fullBytes int
	fullPix   int
}

func (h *sharpening) drewAll(s *screen, n int) {
	h.rough = make([]bool, ((s.rW+tile-1)/tile)*((s.rH+tile-1)/tile))
	for i := range h.rough {
		h.rough[i] = s.bits != 0 && s.bits < fineBits
	}
	h.fullBytes, h.fullPix = n, s.rW*s.rH
	h.lastChange = time.Now()
	h.lastBig = h.lastChange
}

func (h *sharpening) drewTile(i, bits int) {
	if i < len(h.rough) {
		h.rough[i] = bits != 0 && bits < fineBits
	}
}

func (h *sharpening) wrote(n int, d time.Duration) {
	if n >= 8<<10 && d > 100*time.Millisecond {
		h.rate, h.rateAt = float64(n)/d.Seconds(), time.Now()
	}
}

// seconds is how long a whole picture of pix pixels would take on the link,
// or 0 when its speed isn't known.
func (h *sharpening) seconds(pix int, now time.Time) float64 {
	if h.rate == 0 || h.fullPix == 0 || now.Sub(h.rateAt) > rateLasts {
		return 0
	}
	// Base64 makes it a third larger on the wire.
	return float64(h.fullBytes) * 4 / 3 * float64(pix) / float64(h.fullPix) / h.rate
}

// changed notes that n of the picture's tiles changed. It says whether to
// draw this change at 1×: a big one, on a link that couldn't keep up at 2×.
func (h *sharpening) changed(s *screen, n, of int) (coarse bool) {
	now := time.Now()
	h.lastChange = now
	if n <= smallChange || n*4 < of {
		return false
	}
	h.lastBig = now
	return h.wasSlow && s.density > 1 && !h.oneX && h.seconds(h.fullPix, now) > 0.25
}

func (h *sharpening) hasRough() bool {
	for _, r := range h.rough {
		if r {
			return true
		}
	}
	return false
}

// wanted says whether anything on screen could be sharper.
func (h *sharpening) wanted(s *screen) bool {
	return h.hasRough() || s.degraded && !h.oneX && s.density < h.density
}

// step sharpens a little, if it has been quiet long enough.
func (h *sharpening) step(s *screen, now time.Time) {
	if now.Sub(h.lastChange) < stillFor {
		return
	}
	if h.hasRough() {
		var b bytes.Buffer
		s.drawTiles(&b, h.rough, fineBits, false, stepBytes)
		s.write(b.Bytes())
		return
	}
	if !h.wanted(s) || now.Sub(h.lastBig) < calmFor {
		return
	}
	pix := min(s.fb.W, s.imgW*h.density) * min(s.fb.H, s.imgH*h.density)
	if h.seconds(pix, now) > swapBudget {
		return
	}
	s.density, s.degraded = h.density, false
	s.swap()
	glog.printf("still: back to %d×", s.density)
}
