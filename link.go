package main

// The connection under a view. When it drops, the picture stays up and the
// connection is made again underneath, for a couple of minutes, before Glance
// gives up. Nothing typed or clicked meanwhile is kept: by the time it
// arrived, something else could be in front.

import (
	"errors"
	"strings"
	"sync/atomic"
	"time"
)

const (
	redialEvery = 2 * time.Second
	redialFor   = 2 * time.Minute
)

// errRefused is a login the machine turned down: trying again won't help, and
// could lock the account.
var errRefused = errors.New("login refused")

type link struct {
	c    atomic.Pointer[rfbConn] // nil while down
	dial func() (*rfbConn, error)
}

func newLink(c *rfbConn, dial func() (*rfbConn, error)) *link {
	l := &link{dial: dial}
	l.c.Store(c)
	return l
}

// drop closes the connection, if there is one.
func (l *link) drop() {
	if c := l.c.Swap(nil); c != nil {
		c.rw.Close()
	}
}

// redial connects again, trying every so often until limit has passed. It
// returns the last error when it gives up, and stops at once if the login is
// refused.
func (l *link) redial(every, limit time.Duration) (*rfbConn, error) {
	start := time.Now()
	time.Sleep(every / 2) // a server that hangs up at once isn't hammered
	for try := 1; ; try++ {
		c, err := l.dial()
		if err == nil {
			glog.printf("reconnected on try %d, after %s", try, time.Since(start).Round(time.Millisecond))
			return c, nil
		}
		glog.printf("reconnect try %d: %v", try, err)
		if errors.Is(err, errRefused) || strings.Contains(err.Error(), "login rex-glance speaks") || time.Since(start)+every > limit {
			return nil, err
		}
		time.Sleep(every)
	}
}
