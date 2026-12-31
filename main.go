// rex-glance: jump onto another machine's screen from a Rex pane, fast, to do
// something by hand. See README.md.
package main

import (
	"fmt"
	"os"
)

const usage = `rex-glance: another machine's screen in a Rex pane.
For quick fixes, not long sessions: it trades picture quality for speed.

  rex-glance look <machine> [--user U] [--ask] [--fast | --slow] [--snapshot out.png]
                       that machine's screen here: click, scroll and type
                       on it. On a Mac, Ctrl+Option+key sends ⌘key.
                       Ctrl-] or the Done button quits. − and + on the status
                       line zoom, and so does Ctrl with the wheel
  rex-glance look --choose Name=host …
                       ask in this window which machine, then look
  rex-glance reach <machine>
                       can its screen sharing be reached, and how (no login)
  rex-glance bench <machine> [--seconds N]
                       measure its screen sharing: first frame, encodings, and
                       input-to-update time (nudges the pointer, never clicks)
  rex-glance probe     what this terminal can do: sizes, in-place redraws, mouse
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		return
	}
	var err error
	switch os.Args[1] {
	case "look":
		err = lookCmd(os.Args[2:])
	case "reach":
		err = reachCmd(os.Args[2:])
	case "bench":
		err = benchCmd(os.Args[2:])
	case "probe":
		err = probe()
	case "rawprobe":
		err = rawprobe()
	default:
		fmt.Print(usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "rex-glance:", err)
		os.Exit(1)
	}
}
