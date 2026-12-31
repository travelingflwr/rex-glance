package main

// Zoom: part of the machine's screen, larger, for small text and small
// panes. The whole screen is one kitty image and the pane shows a crop of it,
// so moving the view sends only what hasn't been drawn yet, and nothing at
// all once the quiet moments have filled in the rest. The stops and the glide
// at the edges follow Echo's (github.com/theiskaa/echo, MIT).

import (
	"bytes"
	"fmt"
	"math"
	"time"
)

const (
	wheelZoom  = 1.12                    // one notch with Ctrl
	glideEvery = 40 * time.Millisecond   // how often a glide moves
	glideAfter = 150 * time.Millisecond  // resting at the edge this long starts one
	glideStop  = 1500 * time.Millisecond // a pointer this quiet may have left the pane
	glideSpeed = 1200.0                  // points a second at the very edge
	tapEdge    = 0.18                    // a tap this near an edge, as a share of the view…
	tapSlide   = 0.4                     // …slides the view this far
)

// Zoom buttons on the status line, left of Done.
const (
	zoomOutLabel = " − "
	zoomInLabel  = " + "
)

// aim is where the view should be. The input side sets it and the mover
// draws it, so a zoom or a glide never holds up a click.
type aim struct {
	scale  float64 // pane points for each of the machine's pixels; 0 is Fit
	cx, cy float64 // the middle of the view, on the machine's screen
}

// viewport is what part of the machine's screen shows, in its pixels.
type viewport struct{ x, y, w, h float64 }

// unit is the scale called 100%. A pane that reports device pixels has about
// twice as many to a point.
func (p *place) unit() float64 {
	if p.cw >= 14 {
		return 2
	}
	return 1
}

func (p *place) most() float64 { return max(2*p.unit(), p.fit) }

// scaleNow is the scale a is drawn at.
func (p *place) scaleNow(a aim) float64 {
	if a.scale == 0 {
		return p.fit
	}
	return a.scale
}

// at is a with another scale: Fit at or under it, and never past the most.
func (p *place) at(a aim, scale float64) aim {
	if scale <= p.fit*1.01 {
		return aim{cx: float64(p.fbW) / 2, cy: float64(p.fbH) / 2}
	}
	a.scale = min(scale, p.most())
	return a
}

// zoomStep is the next zoom in or out: half as much again, stopping at 100%
// where a step would pass it.
func (p *place) zoomStep(a aim, in bool) aim {
	now := p.scaleNow(a)
	next, u := now*1.5, p.unit()
	if !in {
		next = now / 1.5
	}
	if (now < u*0.99 && next > u) || (now > u*1.01 && next < u) {
		next = u
	}
	return p.at(a, next)
}

// zoomAt zooms by a factor, keeping the machine's pixel at x,y where it is.
func (p *place) zoomAt(a aim, factor, x, y float64) aim {
	old := p.scaleNow(a)
	b := p.at(a, old*factor)
	if b.scale == 0 {
		return b
	}
	k := old / b.scale
	b.cx, b.cy = x+(a.cx-x)*k, y+(a.cy-y)*k
	return p.within(b)
}

// within keeps the view on the machine's screen.
func (p *place) within(a aim) aim {
	if a.scale == 0 {
		return a
	}
	hw, hh := float64(p.availW)/a.scale/2, float64(p.availH)/a.scale/2
	hold := func(c, half, size float64) float64 {
		if 2*half >= size {
			return size / 2
		}
		return min(max(c, half), size-half)
	}
	a.cx, a.cy = hold(a.cx, hw, float64(p.fbW)), hold(a.cy, hh, float64(p.fbH))
	return a
}

// toMachine is the machine's pixel under a point of the picture.
func (p *place) toMachine(px, py int) (x, y int) {
	x = int(p.view.x + float64(clamp(px, 0, p.imgW-1))*p.view.w/float64(max(p.imgW, 1)))
	y = int(p.view.y + float64(clamp(py, 0, p.imgH-1))*p.view.h/float64(max(p.imgH, 1)))
	return clamp(x, 0, max(p.fbW-1, 0)), clamp(y, 0, max(p.fbH-1, 0))
}

// depth is how far into the band at either end v is: -1 at the low edge, 1 at
// the high one, 0 in between.
func depth(v, size, band float64) float64 {
	switch {
	case v < band:
		return -min(1, (band-v)/band)
	case v > size-band:
		return min(1, (v-size+band)/band)
	}
	return 0
}

// pan is the pointer as the zoom sees it. Guarded by screen.pmu.
type pan struct {
	want   aim
	px, py int       // the pointer, in the picture's points
	inside bool      // it's over the picture
	hovers bool      // this pointer moves without a button: a mouse, not a finger
	moves  int       // moves with no button so far
	edge   time.Time // since when it has rested at an edge
	heard  time.Time // the last mouse event
	last   time.Time // when a glide last moved
	ms     *mouseState
}

// note takes a mouse event as it's sent, and moves the view for a tap near
// an edge: a finger can't rest there, so the view slides once it lifts.
func (n *pan) note(p *place, ev event, px, py int) {
	n.px, n.py, n.heard = px, py, time.Now()
	n.inside = px >= 0 && py >= 0 && px < p.imgW && py < p.imgH
	if ev.motion && ev.button == 3 {
		n.moves++
		n.hovers = n.moves > 3 // a tap may come with a move of its own
	}
	if !n.inside || n.want.scale == 0 {
		n.edge = time.Time{}
		return
	}
	if !n.hovers && !ev.press && !ev.motion && ev.button == 0 {
		dx := depth(float64(px), float64(p.imgW), tapEdge*float64(p.imgW))
		dy := depth(float64(py), float64(p.imgH), tapEdge*float64(p.imgH))
		n.want.cx += sign(dx) * tapSlide * p.view.w
		n.want.cy += sign(dy) * tapSlide * p.view.h
		n.want = p.within(n.want)
	}
}

func sign(v float64) float64 {
	switch {
	case v > 0:
		return 1
	case v < 0:
		return -1
	}
	return 0
}

// glide moves the view while a mouse pointer rests near an edge of it, faster
// the nearer the edge. It says whether the pointer is still at an edge the
// view can move past.
func (n *pan) glide(p *place, now time.Time) bool {
	if n.want.scale == 0 || !n.inside || !n.hovers || now.Sub(n.heard) > glideStop {
		n.edge = time.Time{}
		return false
	}
	band := 1.5 * float64(p.ch)
	dx := depth(float64(n.px), float64(p.imgW), band)
	dy := depth(float64(n.py), float64(p.imgH), band)
	step := min(now.Sub(n.last), 2*glideEvery)
	n.last = now
	move := glideSpeed * p.unit() * step.Seconds() / n.want.scale
	next := n.want
	next.cx += move * dx * math.Abs(dx)
	next.cy += move * dy * math.Abs(dy)
	next = p.within(next)
	if dx == 0 && dy == 0 || next == n.want {
		n.edge = time.Time{}
		return false
	}
	if n.edge.IsZero() {
		n.edge = now
	}
	if now.Sub(n.edge) >= glideAfter {
		n.want = next
	}
	return true
}

// zoomKey handles what zooms: the buttons on the status line, and the wheel
// with Ctrl held. It says whether ev was one of them.
func (s *screen) zoomKey(ev event) bool {
	if !ev.mouse || !ev.press {
		return false
	}
	p := s.where()
	s.pmu.Lock()
	defer s.pmu.Unlock()
	a := s.pan.want
	if a.scale == 0 {
		a.cx, a.cy = float64(p.fbW)/2, float64(p.fbH)/2
	}
	switch {
	case ev.ctrl && (ev.button == 64 || ev.button == 65):
		// From where the view is going, not where it's drawn: notches come
		// faster than draws.
		k := p.scaleNow(a)
		x := a.cx + (float64(ev.x-p.offC*p.cw)-float64(p.imgW)/2)/k
		y := a.cy + (float64(ev.y-p.offR*p.ch)-float64(p.imgH)/2)/k
		f := wheelZoom
		if ev.button == 65 {
			f = 1 / f
		}
		a = p.zoomAt(a, f, x, y)
	case !ev.motion && ev.button == 0 && p.ch > 0 && p.outAt > 0 && ev.y/p.ch == p.rows-1 &&
		ev.x/p.cw >= p.outAt-1 && ev.x/p.cw < p.doneAt-1:
		in := ev.x/p.cw >= p.outAt-1+len([]rune(zoomOutLabel))
		if a.scale == 0 && s.pan.ms != nil && s.pan.ms.moved { // from Fit, go to where they last pointed
			a.cx, a.cy = float64(s.pan.ms.x), float64(s.pan.ms.y)
		}
		a = p.within(p.zoomStep(a, in))
	default:
		return false
	}
	s.pan.want = a
	s.nudge()
	return true
}

// nudge wakes the mover.
func (s *screen) nudge() {
	select {
	case s.moved <- struct{}{}:
	default:
	}
}

// mover draws the view where the input side wants it, and glides it while
// the pointer rests at an edge.
func (s *screen) mover(l *link) {
	for {
		var tick <-chan time.Time
		s.pmu.Lock()
		if s.pan.glide(s.where(), time.Now()) {
			tick = time.After(glideEvery)
		}
		want := s.pan.want
		s.pmu.Unlock()

		s.mu.Lock()
		moved := want != s.aim
		if moved {
			s.aim = want
			s.show()
		}
		s.mu.Unlock()
		if moved {
			s.follow(l)
		}
		select {
		case <-s.moved:
		case <-tick:
		}
	}
}

// follow tells the machine where a mouse pointer is now that the view moved
// under it, so hovering and dragging carry on across an edge.
func (s *screen) follow(l *link) {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	n := &s.pan
	c := l.c.Load()
	if c == nil || n.ms == nil || !n.hovers || !n.inside {
		return
	}
	x, y := s.where().toMachine(n.px, n.py)
	if x != n.ms.x || y != n.ms.y {
		n.ms.x, n.ms.y = x, y
		c.pointer(n.ms.held, x, y)
	}
}

// ---- drawing it ------------------------------------------------------------

// crop is the part of the drawn picture the pane shows.
func (s *screen) crop() (x, y, w, h int) {
	if s.view.w == 0 {
		return 0, 0, s.rW, s.rH
	}
	fx, fy := float64(s.rW)/float64(s.fb.W), float64(s.rH)/float64(s.fb.H)
	w = clamp(int(s.view.w*fx+0.5), 1, s.rW)
	h = clamp(int(s.view.h*fy+0.5), 1, s.rH)
	return clamp(int(s.view.x*fx+0.5), 0, s.rW-w), clamp(int(s.view.y*fy+0.5), 0, s.rH-h), w, h
}

// visible marks the tiles the crop touches.
func (s *screen) visible() []bool {
	cols, rows := s.grid()
	x, y, w, h := s.crop()
	v := make([]bool, cols*rows)
	for ty := y / tile; ty <= (y+h-1)/tile; ty++ {
		for tx := x / tile; tx <= (x+w-1)/tile; tx++ {
			v[ty*cols+tx] = true
		}
	}
	return v
}

func (s *screen) grid() (cols, rows int) { return (s.rW + tile - 1) / tile, (s.rH + tile - 1) / tile }

// put adds the command that shows the crop, in place of what's there.
func (s *screen) put(b *bytes.Buffer) {
	x, y, w, h := s.crop()
	fmt.Fprintf(b, "\x1b[%d;%dH\x1b_Ga=p,i=%d,p=1,x=%d,y=%d,w=%d,h=%d,c=%d,r=%d,C=1,q=2\x1b\\",
		s.offR+1, s.offC+1, s.img, x, y, w, h, s.cols, s.crows)
}

// show brings the pane to where aim says. A picture of the right size is
// already there more often than not: then it's only moved, with what it's
// missing drawn first.
func (s *screen) show() {
	box := [4]int{s.offC, s.offR, s.cols, s.crows}
	s.layout()
	var b bytes.Buffer
	b.WriteString("\x1b7")
	if s.img != 0 && s.rW == s.drawnW && s.rH == s.drawnH && len(s.shown) == len(s.fb.Pix) {
		if s.missing(&b); b.Len() > 2 {
			s.sharpen.lastChange = time.Now()
		}
		s.put(&b)
	} else {
		old := max(s.img, 1)
		s.img = 3 - old
		s.picture(&b)
		fmt.Fprintf(&b, "\x1b_Ga=d,d=I,i=%d,q=2\x1b\\", old)
	}
	if box != [4]int{s.offC, s.offR, s.cols, s.crows} {
		s.surround(&b)
	}
	b.WriteString("\x1b[0m\x1b8")
	s.write(b.Bytes())
	s.status()
}

// missing draws the visible tiles that were never drawn, or changed while out
// of sight.
func (s *screen) missing(b *bytes.Buffer) {
	need := s.visible()
	for i := range need {
		need[i] = need[i] && s.behind[i]
	}
	s.drawTiles(b, need, s.bits, true, 0)
}

// surround clears the pane around the picture and draws the frame, without
// touching the picture.
func (s *screen) surround(b *bytes.Buffer) {
	b.WriteString(bg(colBackdrop))
	for r := 1; r < s.rows; r++ {
		if r <= s.offR || r > s.offR+s.crows {
			fmt.Fprintf(b, "\x1b[%d;1H\x1b[%dX", r, s.paneCols)
			continue
		}
		if s.offC > 0 {
			fmt.Fprintf(b, "\x1b[%d;1H\x1b[%dX", r, s.offC)
		}
		if n := s.paneCols - s.offC - s.cols; n > 0 {
			fmt.Fprintf(b, "\x1b[%d;%dH\x1b[%dX", r, s.offC+s.cols+1, n)
		}
	}
	if s.framed {
		s.frame(b)
	}
}
