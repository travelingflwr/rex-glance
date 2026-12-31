package main

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

// slowWriter runs during each write, standing in for what happens while a
// draw is on its way.
type slowWriter struct{ during func() }

func (w slowWriter) Write(p []byte) (int, error) { w.during(); return len(p), nil }

func testScreen(out *bytes.Buffer, w, h, bits int) *screen {
	s := &screen{out: out, fb: newFramebuffer(w, h), rW: w, rH: h, bits: bits, img: 1}
	s.buildMaps()
	s.shown = append([]byte(nil), s.fb.Pix...)
	s.sharpen.drewAll(s, 1000, w*h, make([]bool, ((w+tile-1)/tile)*((h+tile-1)/tile)))
	for i := range s.sharpen.rough {
		s.sharpen.rough[i] = false
	}
	return s
}

// What's drawn is what's remembered as drawn, even when the framebuffer has
// moved on: otherwise the later change is taken for already shown.
func TestDrawsWhatItRemembers(t *testing.T) {
	var out bytes.Buffer
	s := testScreen(&out, 64, 64, 5)
	s.fb.put(3, 3, 80, 80, 80)
	s.remember(0, 0, 32, 32)
	s.fb.put(3, 3, 255, 255, 255) // the next update lands mid-draw
	if pix := s.sampleOut(0, 0, 32, 32); pix[(3*32+3)*3] != 80 {
		t.Fatalf("drew %d, remembered 80", pix[(3*32+3)*3])
	}
	s.patch([]Rect{{3, 3, 1, 1}})
	if !bytes.Contains(out.Bytes(), []byte("a=f,i=1")) {
		t.Fatal("the later change was never drawn")
	}
}

func TestColoursComeBackWhenStill(t *testing.T) {
	var out bytes.Buffer
	s := testScreen(&out, 640, 640, 4)
	for i := range s.fb.Pix {
		s.fb.Pix[i] = byte(i * 7919 >> 3)
	}
	s.patch([]Rect{{0, 0, 640, 640}})
	if !s.sharpen.wanted(s) {
		t.Fatal("a coarse draw left nothing to sharpen")
	}
	out.Reset()
	s.sharpen.step(s, time.Now())
	if out.Len() != 0 {
		t.Fatal("sharpened before it was still")
	}
	later := time.Now().Add(time.Second)
	steps := 0
	for s.sharpen.wanted(s) && steps < 1000 {
		out.Reset()
		s.sharpen.step(s, later)
		if out.Len() > 4*stepBytes {
			t.Fatalf("one step sent %d bytes", out.Len())
		}
		steps++
	}
	if steps < 2 || s.sharpen.wanted(s) {
		t.Fatalf("done=%v after %d steps", !s.sharpen.wanted(s), steps)
	}
	// A typed letter goes out in full colour at once.
	s.fb.put(5, 5, 1, 200, 3)
	s.patch([]Rect{{5, 5, 1, 1}})
	if s.sharpen.wanted(s) {
		t.Fatal("a small change went out coarse")
	}
}

func TestBackTo2xOnlyWhenTheLinkCan(t *testing.T) {
	for _, c := range []struct {
		name string
		rate float64
		age  time.Duration
		want int
	}{
		{"fast enough", 10e6, 0, 2},
		{"too slow", 1000, 0, 1},
		{"slow, but long ago", 1000, time.Minute, 2},
	} {
		var out bytes.Buffer
		s := testScreen(&out, 640, 640, 5)
		s.imgW, s.imgH = 320, 320
		s.density, s.degraded, s.sharpen.density = 1, true, 2
		now := time.Now().Add(2 * time.Second)
		s.sharpen.rate, s.sharpen.rateAt = c.rate, now.Add(-c.age)
		s.sharpen.step(s, now)
		if s.density != c.want {
			t.Errorf("%s: %d×, want %d×", c.name, s.density, c.want)
		}
		if c.want == 2 { // the new picture is there before the old one goes
			put, del := bytes.Index(out.Bytes(), []byte("a=p,i=2")), bytes.Index(out.Bytes(), []byte("a=d,d=I,i=1"))
			if put < 0 || del < put {
				t.Errorf("%s: new picture at %d, old deleted at %d", c.name, put, del)
			}
		}
	}
}

// A click goes out while a draw is stuck on a slow link.
func TestClickDuringADraw(t *testing.T) {
	var out bytes.Buffer
	s := testScreen(&out, 64, 64, 5)
	s.imgW, s.imgH = 64, 64
	s.place()
	w := &memConn{}
	c := &rfbConn{rw: w, Width: 64, Height: 64}
	clicked := make(chan bool, 1)
	s.out = slowWriter{func() {
		go func() {
			s.send(c, &mouseState{}, event{mouse: true, press: true, x: 5, y: 5})
			clicked <- true
		}()
		select {
		case <-clicked:
		case <-time.After(2 * time.Second):
			t.Error("the click waited for the draw")
		}
	}}
	s.mu.Lock()
	s.write([]byte("x"))
	s.mu.Unlock()
}

func TestQuittingMidDragLetsGo(t *testing.T) {
	w := &memConn{}
	c := &rfbConn{rw: w, Width: 100, Height: 100}
	ms := &mouseState{held: 1, x: 30, y: 40}
	ms.letGo(c)
	b := w.Bytes()
	if len(b) != 6 || b[1] != 0 || binary.BigEndian.Uint16(b[2:]) != 30 || binary.BigEndian.Uint16(b[4:]) != 40 {
		t.Fatalf("release % x", b)
	}
	ms.letGo(c)
	if w.Len() != 6 {
		t.Fatal("released twice")
	}
}

type memConn struct{ bytes.Buffer }

func (*memConn) Close() error { return nil }
