package main

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestRedial(t *testing.T) {
	good := &rfbConn{}
	tries := 0
	l := newLink(nil, func() (*rfbConn, error) {
		if tries++; tries < 3 {
			return nil, errors.New("no route")
		}
		return good, nil
	})
	if c, err := l.redial(time.Millisecond, time.Second); c != good || err != nil || tries != 3 {
		t.Fatalf("got %v, %v after %d tries", c, err, tries)
	}

	// A refused login is never tried twice.
	tries = 0
	l.dial = func() (*rfbConn, error) { tries++; return nil, fmt.Errorf("%w: no", errRefused) }
	if _, err := l.redial(time.Millisecond, time.Second); err == nil || tries != 1 {
		t.Fatalf("%v after %d tries", err, tries)
	}

	// It gives up in the end.
	l.dial = func() (*rfbConn, error) { return nil, errors.New("no route") }
	if _, err := l.redial(time.Millisecond, 20*time.Millisecond); err == nil {
		t.Fatal("never gave up")
	}
}
