package main

import "testing"

func TestHitDone(t *testing.T) {
	// An 80×10 pane of 8×16 cells; the button is the last 8 cells of the
	// bottom row.
	s := &screen{rows: 10, paneCols: 80, cw: 8, ch: 16, doneCol: 80 - 8}
	tap := func(col, row int) event {
		return event{mouse: true, press: true, x: col*8 + 3, y: row*16 + 5}
	}
	for _, c := range []struct {
		name string
		ev   event
		want bool
	}{
		{"on the button", tap(75, 9), true},
		{"first cell of the button", tap(71, 9), true},
		{"left of the button", tap(60, 9), false},
		{"above the status line", tap(75, 8), false},
		{"a move, not a tap", event{mouse: true, motion: true, x: 75 * 8, y: 9 * 16}, false},
		{"right button", event{mouse: true, press: true, button: 2, x: 75 * 8, y: 9 * 16}, false},
		{"a key", event{keysym: 'a'}, false},
	} {
		if got := s.hitDone(c.ev); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
