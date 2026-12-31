package main

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"io"
	"math"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeTerm keeps the images Glance sends, and which part of which is shown,
// as a terminal would.
type fakeTerm struct {
	t     *testing.T
	imgs  map[int]*termImage
	shown map[string]int // the last placement
	keys  map[string]string
	data  []byte
	sent  int
}

type termImage struct {
	w, h int
	pix  []byte
}

var apc = regexp.MustCompile(`(?s)\x1b_G([^;\x1b]*);?([^\x1b]*)\x1b\\`)

func (f *fakeTerm) Write(p []byte) (int, error) {
	f.sent += len(p)
	for _, m := range apc.FindAllSubmatch(p, -1) {
		k := map[string]string{}
		for _, kv := range strings.Split(string(m[1]), ",") {
			if a, b, ok := strings.Cut(kv, "="); ok {
				k[a] = b
			}
		}
		if k["a"] != "" {
			f.keys, f.data = k, nil
		}
		f.data = append(f.data, m[2]...)
		if k["m"] != "1" {
			f.run()
		}
	}
	return len(p), nil
}

func (f *fakeTerm) run() {
	n := func(k string) int { v, _ := strconv.Atoi(f.keys[k]); return v }
	pixels := func() []byte {
		raw, _ := base64.StdEncoding.DecodeString(string(f.data))
		z, err := zlib.NewReader(bytes.NewReader(raw))
		if err != nil {
			f.t.Fatal(err)
		}
		b, _ := io.ReadAll(z)
		if len(b) != n("s")*n("v")*3 {
			f.t.Fatalf("%d bytes for %dx%d", len(b), n("s"), n("v"))
		}
		return b
	}
	switch f.keys["a"] {
	case "t":
		f.imgs[n("i")] = &termImage{n("s"), n("v"), pixels()}
	case "f":
		im, b := f.imgs[n("i")], pixels()
		if im == nil || n("x")+n("s") > im.w || n("y")+n("v") > im.h {
			f.t.Fatalf("edit off the image: %v", f.keys)
		}
		for y := 0; y < n("v"); y++ {
			copy(im.pix[((n("y")+y)*im.w+n("x"))*3:], b[y*n("s")*3:(y+1)*n("s")*3])
		}
	case "p":
		im := f.imgs[n("i")]
		if im == nil || n("x")+n("w") > im.w || n("y")+n("h") > im.h {
			f.t.Fatalf("shows what isn't there: %v", f.keys)
		}
		f.shown = map[string]int{"i": n("i"), "x": n("x"), "y": n("y"), "w": n("w"), "h": n("h")}
	case "d":
		delete(f.imgs, n("i"))
		if f.shown != nil && f.shown["i"] == n("i") {
			f.shown = nil
		}
	}
}

// check compares what the pane shows with the machine's screen. off is how
// far a channel may be, for fewer colours.
func (f *fakeTerm) check(s *screen, off int, when string) {
	f.t.Helper()
	x, y, w, h := s.crop()
	if f.shown == nil || f.shown["x"] != x || f.shown["y"] != y || f.shown["w"] != w || f.shown["h"] != h {
		f.t.Fatalf("%s: shows %v, want %d,%d %dx%d", when, f.shown, x, y, w, h)
	}
	im := f.imgs[f.shown["i"]]
	saved := s.shown
	s.shown = nil // sample the framebuffer itself
	want := s.sampleOut(x, y, w, h)
	s.shown = saved
	for i := range want {
		got := im.pix[((y+i/3/w)*im.w+x+i/3%w)*3+i%3]
		if d := int(got) - int(want[i]); d > off || d < -off {
			f.t.Fatalf("%s: pixel %d,%d is %d, want %d", when, x+i/3%w, y+i/3/w, got, want[i])
		}
	}
}

func zoomScreen(t *testing.T, bits int) (*screen, *fakeTerm) {
	f := &fakeTerm{t: t, imgs: map[int]*termImage{}}
	fb := newFramebuffer(1600, 1000)
	for i := range fb.Pix {
		fb.Pix[i] = byte(i/3%1600/7*13 + i/4800/5*29)
	}
	s := &screen{out: f, fb: fb, density: 1, bits: bits, since: time.Now()}
	s.sharpen.density = 1
	s.full()
	return s, f
}

// Whatever mix of zooming, moving and changing, the pane shows what's there.
func TestZoomShowsTheScreen(t *testing.T) {
	for _, bits := range []int{5, 4} {
		s, f := zoomScreen(t, bits)
		off := 256 >> bits
		f.check(s, off, "first")
		rnd := rand.New(rand.NewSource(1))
		for i := 0; i < 150; i++ {
			when := "step " + strconv.Itoa(i)
			p := s.where()
			switch rnd.Intn(5) {
			case 0:
				s.aim = p.within(p.at(aim{cx: rnd.Float64() * 1600, cy: rnd.Float64() * 1000}, rnd.Float64()*2.5))
				s.show()
			case 1:
				s.aim.cx += rnd.Float64()*600 - 300
				s.aim.cy += rnd.Float64()*600 - 300
				s.aim = p.within(s.aim)
				s.show()
			case 2, 3:
				r := Rect{rnd.Intn(1500), rnd.Intn(900), 1 + rnd.Intn(100), 1 + rnd.Intn(100)}
				for y := r.Y; y < r.Y+r.H; y++ {
					for x := r.X; x < r.X+r.W; x++ {
						s.fb.put(x, y, byte(i*31), byte(i*17), byte(i*7))
					}
				}
				s.patch([]Rect{r})
			case 4:
				s.sharpen.step(s, time.Now().Add(time.Minute))
			}
			f.check(s, off, when)
		}
		for i := 0; s.sharpen.wanted(s); i++ {
			if i > 5000 {
				t.Fatal("never done sharpening")
			}
			s.sharpen.step(s, time.Now().Add(time.Minute))
		}
		f.check(s, 256>>fineBits, "sharp")
	}
}

// Once the rest has been filled in, moving the view sends next to nothing.
func TestMovingIsNearlyFree(t *testing.T) {
	s, f := zoomScreen(t, 5)
	p := s.where()
	s.aim = p.within(p.at(aim{cx: 300, cy: 300}, 1))
	s.show()
	for s.sharpen.wanted(s) {
		s.sharpen.step(s, time.Now().Add(time.Minute))
	}
	f.sent = 0
	s.aim.cx, s.aim.cy = 900, 600
	s.show()
	if f.sent > 1000 {
		t.Fatalf("moving sent %d bytes", f.sent)
	}
	f.check(s, 8, "moved")

	// What changes out of sight sends nothing, and is right when you get there.
	f.sent = 0
	for i := 0; i < 50; i++ {
		s.fb.put(100+i, 100+i, 250, 10, 250)
	}
	s.patch([]Rect{{100, 100, 50, 50}})
	if f.sent != 0 {
		t.Fatalf("a change out of sight sent %d bytes", f.sent)
	}
	s.aim.cx, s.aim.cy = 300, 200
	s.show()
	f.check(s, 8, "back")
}

func TestZoomSteps(t *testing.T) {
	p := &place{fbW: 1920, fbH: 1080, availW: 1000, availH: 600, cw: 8, ch: 16, fit: 0.52}
	a := aim{cx: 960, cy: 540}
	var got []float64
	for i := 0; i < 5; i++ {
		a = p.within(p.zoomStep(a, true))
		got = append(got, math.Round(a.scale*100)/100)
	}
	if want := []float64{0.78, 1, 1.5, 2, 2}; !equal(got, want) {
		t.Fatalf("in: %v, want %v", got, want)
	}
	got = nil
	for i := 0; i < 4; i++ {
		a = p.within(p.zoomStep(a, false))
		got = append(got, math.Round(a.scale*100)/100)
	}
	if want := []float64{1.33, 1, 0.67, 0}; !equal(got, want) {
		t.Fatalf("out: %v, want %v", got, want)
	}
	// Zooming at a point leaves it where it is.
	a = p.within(p.at(aim{cx: 960, cy: 540}, 1))
	b := p.zoomAt(a, 1.12, 1100, 600)
	if d := (1100-a.cx)*a.scale - (1100-b.cx)*b.scale; math.Abs(d) > 0.01 {
		t.Fatalf("the point moved %.2f", d)
	}
}

func equal(a, b []float64) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return len(a) == len(b)
}

func TestEdges(t *testing.T) {
	p := &place{fbW: 1920, fbH: 1080, imgW: 960, imgH: 540, availW: 960, availH: 540, cw: 8, ch: 16, fit: 0.5,
		view: viewport{480, 270, 960, 540}}
	start := aim{scale: 1, cx: 960, cy: 540}

	// A tap near the right edge slides the view that way, once it lifts.
	n := &pan{want: start}
	n.note(p, event{mouse: true, press: true}, 940, 270)
	if n.want != start {
		t.Fatal("moved before the tap lifted")
	}
	n.note(p, event{mouse: true}, 940, 270)
	if n.want.cx <= start.cx || n.want.cy != start.cy {
		t.Fatalf("after the tap: %+v", n.want)
	}
	// One in the middle doesn't.
	n = &pan{want: start}
	n.note(p, event{mouse: true}, 480, 270)
	if n.want != start {
		t.Fatal("a tap in the middle moved the view")
	}

	// A mouse resting at the edge glides, after a moment, and not for ever.
	n = &pan{want: start}
	for i := 0; i < 5; i++ {
		n.note(p, event{mouse: true, motion: true, press: true, button: 3}, 958, 270)
	}
	now := time.Now()
	if !n.glide(p, now) || n.want != start {
		t.Fatal("glided at once")
	}
	if !n.glide(p, now.Add(200*time.Millisecond)) || n.want.cx <= start.cx {
		t.Fatal("never glided")
	}
	if n.glide(p, now.Add(time.Minute)) {
		t.Fatal("still gliding though the pointer may be gone")
	}
}
