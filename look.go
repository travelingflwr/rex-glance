package main

// `rex-glance look <machine>`: connect, log in, and show the screen in this
// pane, redrawing only what changes. --snapshot saves one frame as a PNG
// instead, for checking a connection without a terminal.

import (
	"bytes"
	"compress/zlib"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// pipeConn joins a command's stdout and stdin into one connection.
type pipeConn struct {
	io.Reader
	io.WriteCloser
	cmd  *exec.Cmd
	once sync.Once
}

func (p *pipeConn) Close() error {
	var err error
	p.once.Do(func() {
		p.WriteCloser.Close()
		if p.cmd.Process != nil {
			p.cmd.Process.Kill()
		}
		err = p.cmd.Wait()
	})
	return err
}

// dial reaches the machine's screen-sharing port. It tries ssh's own
// connection to the machine's localhost first (ssh -W: no port opened or
// forwarded anywhere), then, for a server that listens only on its tailnet
// address (wayvnc often does), a direct connection over the tailnet, which
// WireGuard already encrypts. Each is checked by reading the server's
// greeting, which the returned connection hands back first.
func dial(host string, port int) (io.ReadWriteCloser, error) {
	if host == "localhost" || host == "127.0.0.1" {
		return greeted(dialTCP(fmt.Sprintf("127.0.0.1:%d", port), 5*time.Second))
	}
	conn, sshErr := sshTunnel(host, port)
	if sshErr == nil {
		return conn, nil
	}
	conn, err := greeted(dialTCP(net.JoinHostPort(host, fmt.Sprint(port)), 8*time.Second))
	if err != nil {
		return nil, fmt.Errorf("can't reach %s's screen sharing: through ssh, %v; directly, %v", host, sshErr, err)
	}
	return conn, nil
}

// dialTCP connects directly, noticing a dead link in about 15 seconds, as
// sshTunnel does.
func dialTCP(addr string, timeout time.Duration) (io.ReadWriteCloser, error) {
	d := net.Dialer{Timeout: timeout, KeepAliveConfig: net.KeepAliveConfig{
		Enable: true, Idle: 5 * time.Second, Interval: 5 * time.Second, Count: 3}}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		return nil, err // not c: a nil *net.TCPConn in an interface isn't nil
	}
	return c, nil
}

func sshTunnel(host string, port int) (io.ReadWriteCloser, error) {
	cmd := exec.Command("ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8",
		// A dead link ends the view in about 15 seconds rather than freezing it.
		"-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=3",
		"-W", fmt.Sprintf("localhost:%d", port), host)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	conn, err := greeted(&pipeConn{Reader: out, WriteCloser: in, cmd: cmd}, nil)
	if err != nil {
		if msg := firstLine(stderr.String()); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, err
	}
	return conn, nil
}

// greetedConn replays the greeting dial already read.
type greetedConn struct {
	io.Reader
	io.ReadWriteCloser
}

func (g *greetedConn) Read(p []byte) (int, error) { return g.Reader.Read(p) }

// greeted reads the server's 12-byte greeting, so a connection that reaches
// nothing fails here, and returns a connection that reads it again first.
func greeted(conn io.ReadWriteCloser, err error) (io.ReadWriteCloser, error) {
	if err != nil {
		return nil, err
	}
	hello := make([]byte, 12)
	done := make(chan error, 1)
	go func() { _, err := io.ReadFull(conn, hello); done <- err }()
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		err = errors.New("no greeting within 10s")
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &greetedConn{Reader: io.MultiReader(bytes.NewReader(hello), conn), ReadWriteCloser: conn}, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// reachCmd dials and reads the greeting: whether the machine's screen
// sharing can be reached, and how, without logging in.
func reachCmd(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: rex-glance reach <machine>")
	}
	start := time.Now()
	conn, err := dial(args[0], 5900)
	if err != nil {
		return err
	}
	defer conn.Close()
	hello := make([]byte, 12)
	io.ReadFull(conn, hello)
	how := "directly"
	if g, ok := conn.(*greetedConn); ok {
		if _, viaSSH := g.ReadWriteCloser.(*pipeConn); viaSSH {
			how = "through ssh"
		}
	}
	fmt.Printf("%s: %s, %s, in %s\n", args[0], strings.TrimSpace(string(hello)), how, time.Since(start).Round(time.Millisecond))
	return nil
}

func lookCmd(args []string) error {
	fs := flag.NewFlagSet("look", flag.ContinueOnError)
	userName := fs.String("user", "", "the account to log in as (default: yours)")
	port := fs.Int("port", 5900, "the screen-sharing port on that machine")
	snapshot := fs.String("snapshot", "", "save one frame to this PNG and exit")
	fast := fs.Bool("fast", false, "draw at the pane's point size: less sharp on Retina, about a quarter of the data")
	slow := fs.Bool("slow", false, "for a slow link, like a phone on cellular: --fast with fewer colours, about a tenth of the data")
	ask := fs.Bool("ask", false, "ask for the password even if one is saved")
	choose := fs.Bool("choose", false, "ask here which machine, from the ones given as Name=host")
	host := ""
	// The machine may come before or after the flags.
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		host, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *choose {
		specs := fs.Args()
		if host != "" {
			specs = append([]string{host}, specs...)
		}
		ch, err := chooseMachine(parseChoices(specs))
		if errors.Is(err, errChoseNothing) {
			return nil
		}
		if err != nil {
			return err
		}
		host = ch.host
	}
	if host == "" && fs.NArg() > 0 {
		host = fs.Arg(0)
	}
	if host == "" {
		return errors.New("usage: rex-glance look <machine> [--user U] [--snapshot out.png]")
	}
	if *userName == "" {
		if u, err := user.Current(); err == nil {
			*userName = u.Username
		}
	}

	pw, fromKeychain, save, err := password(*userName, host, *ask)
	if err != nil {
		return err
	}
	conn, err := dial(host, *port)
	if err != nil {
		return err
	}
	c, err := handshake(conn, *userName, pw)
	if err != nil && errors.Is(err, io.EOF) {
		// macOS Screen Sharing hangs up on a new viewer for a few seconds
		// after the last one leaves. Wait it out once.
		conn.Close()
		fmt.Fprintln(os.Stderr, "screen sharing is busy; trying again…")
		time.Sleep(3 * time.Second)
		if conn, err = dial(host, *port); err != nil {
			return err
		}
		c, err = handshake(conn, *userName, pw)
	}
	defer conn.Close()
	if err != nil {
		if fromKeychain && strings.Contains(err.Error(), "login refused") {
			return fmt.Errorf("%w (the saved password; run with --ask to type it again)", err)
		}
		return err
	}
	if save {
		if err := keychainSet(*userName, host, pw); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}
	fb := newFramebuffer(c.Width, c.Height)
	if *snapshot != "" {
		return snap(c, fb, *snapshot)
	}
	density, bits := 2, 5
	if *fast || *slow {
		density = 1
	}
	if *slow {
		bits = 4
	}
	return view(newLink(c, func() (*rfbConn, error) {
		conn, err := dial(host, *port)
		if err != nil {
			return nil, err
		}
		c, err := handshake(conn, *userName, pw)
		if err != nil {
			conn.Close()
			return nil, err
		}
		return c, nil
	}), fb, host, density, bits)
}

// snap waits for the first full frame and saves it.
func snap(c *rfbConn, fb *framebuffer, path string) error {
	if err := c.request(false); err != nil {
		return err
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		changed, _, err := c.next(fb)
		if err != nil {
			return err
		}
		if len(changed) > 0 {
			break
		}
	}
	img := image.NewRGBA(image.Rect(0, 0, fb.W, fb.H))
	for i, j := 0, 0; i < len(fb.Pix); i, j = i+3, j+4 {
		img.Pix[j], img.Pix[j+1], img.Pix[j+2], img.Pix[j+3] = fb.Pix[i], fb.Pix[i+1], fb.Pix[i+2], 255
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		return err
	}
	fmt.Printf("%s: %dx%d, saved to %s\n", c.Name, fb.W, fb.H, path)
	return nil
}

// ---- the pane ------------------------------------------------------------

type screen struct {
	mu   sync.Mutex
	out  io.Writer
	fb   *framebuffer
	host string

	// Where the picture sits: imgW×imgH pane points (what the mouse reports
	// in), covering cols×crows cells. It's drawn at rW×rH pixels, up to
	// density times that, and the Rex app fits it to the cells, so text stays
	// sharp on a Retina screen.
	imgW, imgH  int
	cols, crows int
	rW, rH      int
	density     int
	// bits is the colour depth drawn, per channel: 5 (32 shades) looks the
	// same as 8 for screens of text and windows and is a third of the data
	// after compression; 4 flattens see-through backgrounds, and is less.
	bits     int
	rows     int
	xs0, xs1 []int // for each drawn column, the screen columns it averages
	ys0, ys1 []int
	shown    []byte // the framebuffer as last drawn, to skip what didn\'t really change

	frames    int
	bytesSent int
	// paneCols is the pane's width in cells.
	paneCols int
	// Where the picture sits in the pane: offC×offR cells in from the top
	// left, so it's centered. cw×ch is one cell in pane points. framed says
	// a rounded frame is drawn around it (only when there's room).
	offC, offR int
	cw, ch     int
	framed     bool
	// doneCol is the first cell of the Done button on the status line.
	doneCol  int
	since    time.Time
	mac      bool // a Mac: Ctrl+Option sends ⌘
	degraded bool // dropped to 1× because drawing was slow

	down bool // the connection dropped; the picture is the last one

	// Zoom: aim is the view drawn, and view the part of the machine's screen
	// it shows. fit is Fit's scale, and availW×availH the room for a picture.
	aim            aim
	view           viewport
	fit            float64
	availW, availH int
	outCol         int           // the first cell of the zoom buttons, 0 when there's no room
	moved          chan struct{} // wakes the mover
	pmu            sync.Mutex    // guards pan and the mouse's state; never held while drawing
	pan            pan
	// behind marks tiles that aren't as they should be: out of sight, they
	// wait until they're looked at. blank are those never drawn at all.
	behind, blank  []bool
	drawnW, drawnH int // the size of the image on screen
	mapW, mapH     int // the machine's screen size the maps are for

	pos     atomic.Pointer[place] // where the picture sits, for input
	img     int                   // the kitty image on screen, 1 or 2 (0 before the first)
	sharpen sharpening
}

// layout fits the remote screen into the pane, keeping its shape and leaving
// the last row for the status line. It fills the pane even when that's larger
// than the remote screen: on a high-resolution iPad, the screen's own pixels
// would cover only part of it, and bigger is easier to click.
func (s *screen) layout() {
	cols, rows, pw, ph := 80, 24, 640, 384
	if ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ); err == nil && ws.Col > 0 && ws.Row > 1 {
		cols, rows = int(ws.Col), int(ws.Row)
		if ws.Xpixel > 0 && ws.Ypixel > 0 {
			pw, ph = int(ws.Xpixel), int(ws.Ypixel)
		} else {
			pw, ph = cols*8, rows*16
		}
	}
	cw, ch := max(1, pw/cols), max(1, ph/rows)
	// A frame takes a cell on each side, so only draw one when the pane is
	// roomy. On a phone every cell goes to the picture.
	m := 0
	if cols >= 60 && rows >= 16 {
		m = 1
	}
	availW, availH := float64((cols-2*m)*cw), float64((rows-1-2*m)*ch)
	scale := min(availW/float64(s.fb.W), availH/float64(s.fb.H))
	s.fit, s.availW, s.availH = scale, int(availW), int(availH)
	if s.aim.scale > scale {
		scale = s.aim.scale
	}
	c := clamp(int(float64(s.fb.W)*scale/float64(cw)+0.5), 1, cols-2*m)
	r := clamp(int(float64(s.fb.H)*scale/float64(ch)+0.5), 1, rows-1-2*m)
	s.cols, s.crows, s.rows, s.paneCols = c, r, rows, cols
	s.offC, s.offR = (cols-c)/2, (rows-1-r)/2
	s.cw, s.ch, s.framed = cw, ch, m == 1
	s.imgW, s.imgH = c*cw, r*ch
	d := max(1, s.density)
	// Wide cells mean the pane already reports device pixels (Rex on an
	// iPhone or iPad), so 2× would send twice what the screen can show.
	if cw >= 14 {
		d = 1
	}
	fbW, fbH := float64(s.fb.W), float64(s.fb.H)
	s.rW, s.rH = min(s.fb.W, s.imgW*d), min(s.fb.H, s.imgH*d)
	s.view = viewport{0, 0, fbW, fbH}
	if scale > s.fit { // zoomed: the picture is of the whole screen, larger, and the pane shows part of it
		s.rW, s.rH = min(s.fb.W, int(fbW*scale*float64(d)+0.5)), min(s.fb.H, int(fbH*scale*float64(d)+0.5))
		if fbW*scale > availW {
			s.view.w = min(fbW, float64(s.imgW)/scale)
			s.view.x = min(max(s.aim.cx-s.view.w/2, 0), fbW-s.view.w)
		}
		if fbH*scale > availH {
			s.view.h = min(fbH, float64(s.imgH)/scale)
			s.view.y = min(max(s.aim.cy-s.view.h/2, 0), fbH-s.view.h)
		}
	}
	s.buildMaps()
	s.sharpen.oneX = cw >= 14
	s.place()
}

// buildMaps works out, once per layout, which screen pixels each drawn pixel
// averages.
func (s *screen) buildMaps() {
	span := func(n, src int) ([]int, []int) {
		a, b := make([]int, n), make([]int, n)
		for i := 0; i < n; i++ {
			a[i] = i * src / n
			b[i] = max(a[i]+1, (i+1)*src/n)
		}
		return a, b
	}
	s.mapW, s.mapH = s.fb.W, s.fb.H
	s.xs0, s.xs1 = span(s.rW, s.fb.W)
	s.ys0, s.ys1 = span(s.rH, s.fb.H)
}

// sample is the drawn area covering the framebuffer rectangle r, as RGB.
// Each drawn pixel is the average of the screen pixels it covers, so thin
// text strokes survive the shrinking.
func (s *screen) sample(r Rect) (ox, oy, ow, oh int, pix []byte) {
	fx := float64(s.rW) / float64(s.fb.W)
	fy := float64(s.rH) / float64(s.fb.H)
	ox, oy = int(float64(r.X)*fx), int(float64(r.Y)*fy)
	ox1 := min(s.rW, int(float64(r.X+r.W)*fx+0.999))
	oy1 := min(s.rH, int(float64(r.Y+r.H)*fy+0.999))
	ow, oh = ox1-ox, oy1-oy
	if ow <= 0 || oh <= 0 {
		return 0, 0, 0, 0, nil
	}
	return ox, oy, ow, oh, s.sampleOut(ox, oy, ow, oh)
}

// sampleOut is the drawn picture's rectangle at ox,oy, ow×oh, as RGB.
func (s *screen) sampleOut(ox, oy, ow, oh int) []byte {
	ox1, oy1 := ox+ow, oy+oh
	pix := make([]byte, ow*oh*3)
	i := 0
	W := s.fb.W
	src := s.source8()
	for y := oy; y < oy1; y++ {
		y0, y1 := s.ys0[y], s.ys1[y]
		for x := ox; x < ox1; x++ {
			x0, x1 := s.xs0[x], s.xs1[x]
			if y1-y0 == 1 && x1-x0 == 1 {
				copy(pix[i:i+3], src[(y0*W+x0)*3:])
				i += 3
				continue
			}
			var sr, sg, sb, n int
			for yy := y0; yy < y1; yy++ {
				row := (yy*W + x0) * 3
				for xx := x0; xx < x1; xx++ {
					sr += int(src[row])
					sg += int(src[row+1])
					sb += int(src[row+2])
					row += 3
					n++
				}
			}
			pix[i], pix[i+1], pix[i+2] = byte((sr+n/2)/n), byte((sg+n/2)/n), byte((sb+n/2)/n)
			i += 3
		}
	}
	return pix
}

// source8 is the pixels to draw from: the copy in shown, so what's drawn and
// what's remembered as drawn are the same even while the reader is writing
// the next update into the framebuffer.
func (s *screen) source8() []byte {
	if len(s.shown) == len(s.fb.Pix) {
		return s.shown
	}
	return s.fb.Pix
}

// reduceColours keeps the top bits of each channel, copying them into the
// low bits so white stays white. Fewer distinct values compress far better.
func reduceColours(pix []byte, bits int) {
	if bits <= 0 || bits >= 8 {
		return
	}
	var lut [256]byte
	mask := byte(0xff << (8 - bits))
	for v := range lut {
		q := byte(v) & mask
		lut[v] = q | q>>bits | q>>(2*bits)
	}
	for i, v := range pix {
		pix[i] = lut[v]
	}
}

func deflate(b []byte) []byte {
	var buf bytes.Buffer
	w, _ := zlib.NewWriterLevel(&buf, zlib.DefaultCompression)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

// full clears the pane and draws everything again.
func (s *screen) full() {
	s.layout()
	var b bytes.Buffer
	b.WriteString(dropImages)
	// The whole pane in the backdrop color, then the frame, then the picture.
	b.WriteString(bg(colBackdrop) + "\x1b[H\x1b[2J")
	if s.framed {
		s.frame(&b)
	}
	if s.img == 0 {
		s.img = 1
	}
	s.picture(&b)
	b.WriteString("\x1b[0m")
	s.write(b.Bytes())
	s.status()
}

// dropImages deletes both pictures show goes between.
const dropImages = "\x1b_Ga=d,d=I,i=1,q=2\x1b\\\x1b_Ga=d,d=I,i=2,q=2\x1b\\"

// picture adds the whole picture to b, as image img, and shows it. Zoomed in,
// only the tiles in view are drawn; the rest is left blank for later.
func (s *screen) picture(b *bytes.Buffer) {
	s.shown = append(s.shown[:0], s.fb.Pix...)
	s.drawnW, s.drawnH = s.rW, s.rH
	cols, rows := s.grid()
	s.behind, s.blank = make([]bool, cols*rows), make([]bool, cols*rows)
	send := func(data []byte) {
		kitty(b, fmt.Sprintf("a=t,i=%d,f=24,s=%d,v=%d,o=z,q=2", s.img, s.rW, s.rH), data)
	}
	if _, _, w, h := s.crop(); w == s.rW && h == s.rH {
		pix := s.sampleOut(0, 0, s.rW, s.rH)
		reduceColours(pix, s.bits)
		data := deflate(pix)
		s.sharpen.drewAll(s, len(data)*4/3, w*h, s.visible())
		send(data)
	} else {
		pix := make([]byte, s.rW*s.rH*3)
		for i := 0; i < len(pix); i += 3 {
			pix[i], pix[i+1], pix[i+2] = 0x1e, 0x23, 0x26 // colBackdrop
		}
		send(deflate(pix))
		vis := s.visible()
		for i, v := range vis {
			s.behind[i], s.blank[i] = !v, !v
		}
		s.sharpen.drewAll(s, 0, w*h, vis)
		n := b.Len()
		s.drawTiles(b, s.visible(), s.bits, true, 0)
		s.sharpen.fullBytes = b.Len() - n
	}
	s.put(b)
}

// patch redraws what changed, as edits of the image in place. The changes are
// marked on a grid of 32-pixel tiles of the drawn picture, and each run of
// changed tiles along a row is redrawn as one rectangle: a blinking cursor,
// a clock and some typing cost a few tiles, not a box around all three.
func (s *screen) patch(changed []Rect) {
	cols, rows := s.grid()
	if cols == 0 || rows == 0 || s.mapW != s.fb.W || s.mapH != s.fb.H {
		return // the screen just changed size: a full draw is on its way
	}
	if len(s.behind) != cols*rows {
		s.behind, s.blank = make([]bool, cols*rows), make([]bool, cols*rows)
	}
	marked := make([]bool, cols*rows)
	fx := float64(s.rW) / float64(s.fb.W)
	fy := float64(s.rH) / float64(s.fb.H)
	for _, r := range changed {
		x0 := clamp(int(float64(r.X)*fx)/tile, 0, cols-1)
		y0 := clamp(int(float64(r.Y)*fy)/tile, 0, rows-1)
		x1 := clamp(int(float64(r.X+r.W)*fx+0.999-1)/tile, 0, cols-1)
		y1 := clamp(int(float64(r.Y+r.H)*fy+0.999-1)/tile, 0, rows-1)
		for ty := y0; ty <= y1; ty++ {
			for tx := x0; tx <= x1; tx++ {
				marked[ty*cols+tx] = true
			}
		}
	}
	// A server may say a large area changed when only a little did (macOS
	// Screen Sharing reports most of a window for a typed letter): keep only
	// the tiles whose pixels differ from what was last drawn.
	if len(s.shown) == len(s.fb.Pix) {
		for ty := 0; ty < rows; ty++ {
			for tx := 0; tx < cols; tx++ {
				if i := ty*cols + tx; marked[i] && !s.tileChanged(tx*tile, ty*tile, tile) {
					marked[i] = false
				}
			}
		}
	} else {
		s.shown = append(s.shown[:0], s.fb.Pix...)
	}
	// Out of sight, a change waits until it's looked at.
	n, of := 0, 0
	for i, v := range s.visible() {
		if v {
			of++
			n += boolInt(marked[i])
		} else if marked[i] {
			marked[i], s.behind[i] = false, true
		}
	}
	if n == 0 {
		return
	}
	if s.sharpen.changed(s, n, of) {
		s.density, s.degraded = 1, true
		s.show()
		s.frames++
		return
	}
	// A small change, like a typed letter, costs little at full colour.
	bits := s.bits
	if bits != 0 && n <= smallChange {
		bits = max(bits, fineBits)
	}
	var b bytes.Buffer
	s.drawTiles(&b, marked, bits, true, 0)
	s.write(b.Bytes())
	s.frames++
}

// tile is the side of the squares changes are tracked in, in drawn pixels.
const tile = 32

// drawTiles adds the marked tiles to b, each run along a row as one
// rectangle, unmarking them as it goes. fresh takes their pixels from the
// framebuffer first; without it they're what is already shown, drawn again.
// It stops once b holds limit bytes; 0 is no limit.
func (s *screen) drawTiles(b *bytes.Buffer, marked []bool, bits int, fresh bool, limit int) {
	cols, rows := s.grid()
	for ty := 0; ty < rows; ty++ {
		for tx := 0; tx < cols; tx++ {
			if !marked[ty*cols+tx] {
				continue
			}
			if limit > 0 && b.Len() >= limit {
				return
			}
			run := tx
			for run+1 < cols && marked[ty*cols+run+1] {
				run++
			}
			ox, oy := tx*tile, ty*tile
			w, h := min((run+1)*tile, s.rW)-ox, min((ty+1)*tile, s.rH)-oy
			if fresh {
				s.remember(ox, oy, w, h)
			}
			pix := s.sampleOut(ox, oy, w, h)
			reduceColours(pix, bits)
			kitty(b, fmt.Sprintf("a=f,i=%d,r=1,x=%d,y=%d,s=%d,v=%d,f=24,o=z,q=2", max(s.img, 1), ox, oy, w, h), deflate(pix))
			for i := tx; i <= run; i++ {
				if fresh && ty*cols+i < len(s.behind) {
					s.behind[ty*cols+i], s.blank[ty*cols+i] = false, false
				}
				marked[ty*cols+i] = false
				s.sharpen.drewTile(ty*cols+i, bits)
			}
			tx = run
		}
	}
}

// source is the framebuffer area a drawn rectangle comes from.
func (s *screen) source(ox, oy, w, h int) (x0, y0, x1, y1 int) {
	ox1, oy1 := min(ox+w, s.rW), min(oy+h, s.rH)
	return s.xs0[ox], s.ys0[oy], s.xs1[ox1-1], s.ys1[oy1-1]
}

// tileChanged says whether the screen pixels under a drawn tile differ from
// what was last drawn there.
func (s *screen) tileChanged(ox, oy, size int) bool {
	x0, y0, x1, y1 := s.source(ox, oy, min(size, s.rW-ox), min(size, s.rH-oy))
	for y := y0; y < y1; y++ {
		i, j := (y*s.fb.W+x0)*3, (y*s.fb.W+x1)*3
		if !bytes.Equal(s.fb.Pix[i:j], s.shown[i:j]) {
			return true
		}
	}
	return false
}

// remember notes the screen pixels under a drawn rectangle as shown.
func (s *screen) remember(ox, oy, w, h int) {
	x0, y0, x1, y1 := s.source(ox, oy, w, h)
	for y := y0; y < y1; y++ {
		i, j := (y*s.fb.W+x0)*3, (y*s.fb.W+x1)*3
		copy(s.shown[i:j], s.fb.Pix[i:j])
	}
}

func (s *screen) write(b []byte) {
	t0 := time.Now()
	s.out.Write(b)
	s.bytesSent += len(b)
	s.sharpen.wrote(len(b), time.Since(t0))
}

// place is where the picture and the Done button are. Input reads it without
// the screen's lock, which is held while a draw goes out: a click never
// waits behind a slow one.
type place struct {
	imgW, imgH, fbW, fbH int
	offC, offR, cw, ch   int
	rows, doneAt, outAt  int
	availW, availH       int
	fit                  float64
	view                 viewport
}

func (s *screen) place() {
	p := &place{imgW: s.imgW, imgH: s.imgH, offC: s.offC, offR: s.offR, cw: s.cw, ch: s.ch,
		rows: s.rows, doneAt: s.doneCol, outAt: s.outCol, availW: s.availW, availH: s.availH, fit: s.fit, view: s.view}
	if s.fb != nil {
		p.fbW, p.fbH = s.fb.W, s.fb.H
	}
	if p.view.w == 0 {
		p.view = viewport{0, 0, float64(p.fbW), float64(p.fbH)}
	}
	s.pos.Store(p)
}

func (s *screen) where() *place {
	if s.pos.Load() == nil {
		s.place()
	}
	return s.pos.Load()
}

// send passes one event to the machine: a mouse report mapped from the
// picture to the screen, or a key with its modifiers pressed around it.
func (s *screen) send(c *rfbConn, ms *mouseState, ev event) error {
	if ev.mouse {
		p := s.where()
		px, py := ev.x-p.offC*p.cw, ev.y-p.offR*p.ch
		s.pmu.Lock()
		defer s.pmu.Unlock()
		if (ms.held == 0 || ev.press && !ev.motion) && (px < 0 || py < 0 || px >= p.imgW || py >= p.imgH) {
			// Outside the picture (the frame, the status line) nothing goes to
			// the machine, unless it's a drag that started inside.
			s.pan.inside = false
			return nil
		}
		x, y := p.toMachine(px, py)
		ms.x, ms.y, ms.moved = x, y, true
		s.pan.ms = ms
		defer func() {
			if s.pan.note(p, ev, px, py); s.pan.want.scale != 0 {
				s.nudge()
			}
		}()
		for _, mask := range ms.pointer(ev) {
			if err := c.pointer(mask, x, y); err != nil {
				return err
			}
		}
		return nil
	}
	var mods []uint32
	for _, m := range []struct {
		on bool
		ks uint32
	}{{ev.ctrl, ksControlL}, {ev.alt, ksAltL}, {ev.shift, ksShiftL}, {ev.super, ksSuperL}} {
		if m.on {
			mods = append(mods, m.ks)
		}
	}
	for _, m := range mods {
		if err := c.key(true, m); err != nil {
			return err
		}
	}
	if err := c.key(true, ev.keysym); err != nil {
		return err
	}
	if err := c.key(false, ev.keysym); err != nil {
		return err
	}
	for i := len(mods) - 1; i >= 0; i-- {
		if err := c.key(false, mods[i]); err != nil {
			return err
		}
	}
	return nil
}

// Colors, from Everforest (hard), the theme the rest of the setup uses.
const (
	colBackdrop = "1e2326" // bg_dim: around the picture and under the status line
	colFrame    = "414b50" // bg3
	colText     = "ddd0b4" // fg
	colMuted    = "859289" // grey1
	colGood     = "a7c080" // green
	colSlow     = "dbbc7f" // yellow
	colDone     = "e69875" // orange
)

func rgb(hex string) string {
	var r, g, b int
	fmt.Sscanf(hex, "%02x%02x%02x", &r, &g, &b)
	return fmt.Sprintf("%d;%d;%d", r, g, b)
}
func fg(hex string) string { return "\x1b[38;2;" + rgb(hex) + "m" }
func bg(hex string) string { return "\x1b[48;2;" + rgb(hex) + "m" }

// frame draws a rounded line one cell outside the picture.
func (s *screen) frame(b *bytes.Buffer) {
	top, left := s.offR, s.offC // 1-based rows and columns of the frame
	line := strings.Repeat("─", s.cols)
	b.WriteString(fg(colFrame))
	fmt.Fprintf(b, "\x1b[%d;%dH╭%s╮", top, left, line)
	for r := 1; r <= s.crows; r++ {
		fmt.Fprintf(b, "\x1b[%d;%dH│\x1b[%d;%dH│", top+r, left, top+r, left+s.cols+1)
	}
	fmt.Fprintf(b, "\x1b[%d;%dH╰%s╯", top+s.crows+1, left, line)
}

// doneLabel is the button that ends the view, for a phone or iPad where
// Ctrl-] is hard to type.
const doneLabel = " ✕ Done "

// hitDone says whether a tap or click landed on the Done button.
func (s *screen) hitDone(ev event) bool {
	if !ev.mouse || !ev.press || ev.motion || ev.button != 0 {
		return false
	}
	p := s.where()
	return p.ch > 0 && ev.y/p.ch == p.rows-1 && p.doneAt > 0 && ev.x/p.cw >= p.doneAt-1
}

// letGo releases a button still held, for quitting mid-drag.
func (s *screen) letGo(l *link, ms *mouseState) {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	if c := l.c.Load(); c != nil {
		ms.letGo(c)
	}
}

// setDown says on the status line whether the connection is down.
func (s *screen) setDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
	s.status()
}

func (s *screen) status() {
	secs := time.Since(s.since).Seconds()
	kbs := float64(s.bytesSent) / 1024 / max(secs, 1)
	dot := colGood
	if s.degraded {
		dot = colSlow
	}
	if s.down {
		dot = colDone
	}
	name := " ● " + s.host
	// The details, longest first; the first that fits is shown.
	var details []string
	if s.mac {
		details = append(details, fmt.Sprintf("%d×%d · %.0f/s · %.0f KB/s · ⌃⌥key = ⌘key", s.fb.W, s.fb.H, float64(s.frames)/max(secs, 1), kbs))
	}
	details = append(details,
		fmt.Sprintf("%d×%d · %.0f/s · %.0f KB/s", s.fb.W, s.fb.H, float64(s.frames)/max(secs, 1), kbs),
		fmt.Sprintf("%.0f KB/s", kbs), "")
	if s.degraded { // say so, when there's room
		details = append([]string{"1× slow link · " + details[0]}, details...)
	}
	if s.down {
		details = []string{"Reconnecting…"}
	}
	if s.aim.scale > s.fit {
		pct := fmt.Sprintf("%.0f%%", 100*s.aim.scale/s.where().unit())
		for i, d := range details {
			details[i] = strings.TrimSuffix(pct+" · "+d, " · ")
		}
	}
	width := func(t string) int { return len([]rune(t)) }
	zoom := ""
	if s.paneCols >= 24 {
		zoom = zoomOutLabel + zoomInLabel
	}
	right := width(zoom) + width(doneLabel)
	room := s.paneCols - width(name) - right - 1
	if room < 0 { // too narrow even for the name: just the button
		name = ""
		room = s.paneCols - right - 1
	}
	detail := ""
	for _, d := range details {
		if d == "" || width(d)+3 <= room {
			detail = d
			break
		}
	}
	gap := max(0, room-width(detail)-boolInt(detail != "")*3)
	s.doneCol = s.paneCols - width(doneLabel) // 1-based first cell of the button
	s.outCol = 0
	if zoom != "" {
		s.outCol = s.doneCol - width(zoom)
	}
	s.place()
	var b strings.Builder
	fmt.Fprintf(&b, "\x1b7\x1b[%d;1H%s\x1b[2K", s.rows, bg(colBackdrop))
	if name != "" {
		b.WriteString(fg(dot) + " ●" + fg(colText) + strings.TrimPrefix(name, " ●"))
	}
	if detail != "" {
		b.WriteString(fg(colMuted) + "   " + detail)
	}
	b.WriteString(strings.Repeat(" ", gap))
	// No background of its own: Rex on the Mac stretches the last row's
	// colours into the padding below it, so a shaded button bled downward.
	b.WriteString(fg(colText) + zoom)
	b.WriteString(fg(colDone) + "\x1b[1m" + doneLabel + "\x1b[22m" + " ")
	b.WriteString("\x1b[0m\x1b8")
	s.write([]byte(b.String()))
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// maxDraws caps draws a second. Glance is for a quick fix, not for
// watching video, and fewer, fuller draws travel better on a slow link.
const maxDraws = 8

func view(l *link, fb *framebuffer, host string, density, bits int) error {
	c := l.c.Load()
	mac := c.Mac
	defer l.drop()
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return fmt.Errorf("look needs a terminal (or use --snapshot): %w", err)
	}
	defer term.Restore(fd, old)
	s := &screen{out: os.Stdout, fb: fb, host: host, density: density, bits: bits, mac: mac, since: time.Now()}
	s.sharpen.density = density
	s.moved = make(chan struct{}, 1)
	openLog(host)
	glog.printf("screen %dx%d, mac=%v, density %d, %d bits a channel", fb.W, fb.H, mac, density, bits)
	os.Stdout.WriteString("\x1b]2;Glance: " + host + "\x07") // the pane's title
	os.Stdout.WriteString("\x1b[?25l\x1b[?7l")               // hide the cursor, no line wrap
	defer os.Stdout.WriteString(dropImages + "\x1b[0m\x1b[?7h\x1b[?25h\x1b[H\x1b[2J")

	quit := make(chan error, 2)
	defer func() { glog.printf("view ended") }()
	// Mouse reports in pixels: buttons, drags, and moves with no button.
	os.Stdout.WriteString("\x1b[?1003h\x1b[?1006h\x1b[?1016h")
	defer os.Stdout.WriteString("\x1b[?1016l\x1b[?1006l\x1b[?1003l")
	// Clicks and keys go to the machine; Ctrl-] quits. A sequence cut off by
	// a read waits for its rest; a lone Escape is the Escape key once 30 ms
	// pass with nothing after it.
	chunks := make(chan []byte, 64)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				chunks <- append([]byte(nil), buf[:n]...)
			}
			if err != nil {
				close(chunks)
				return
			}
		}
	}()
	go func() {
		var pending []byte
		ms := &mouseState{}
		var last *rfbConn
		// handle sends the events in pending, keeping what's unfinished.
		handle := func(final bool) bool {
			evs, used := parseInput(pending, final)
			pending = append(pending[:0], pending[used:]...)
			for _, ev := range evs {
				if ev.quit || s.hitDone(ev) {
					s.letGo(l, ms)
					quit <- nil
					return false
				}
				if s.zoomKey(ev) {
					continue
				}
				c := l.c.Load()
				if c != last { // a held button went with its connection
					s.pmu.Lock()
					last, ms.held = c, 0
					s.pmu.Unlock()
				}
				if c == nil {
					continue
				}
				if err := s.send(c, ms, commandChord(ev, mac)); err != nil {
					glog.printf("sending input: %v", err)
					c.rw.Close() // the reader sees it, and connects again
				}
			}
			return true
		}
		for {
			var b []byte
			var ok bool
			if len(pending) > 0 {
				select {
				case b, ok = <-chunks:
				case <-time.After(30 * time.Millisecond):
					if !handle(true) {
						return
					}
					continue
				}
			} else {
				b, ok = <-chunks
			}
			if !ok {
				s.letGo(l, ms)
				quit <- nil
				return
			}
			pending = append(pending, b...)
			if !handle(false) {
				return
			}
		}
	}()
	// The pane changed size: lay out and draw again.
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)

	s.mu.Lock()
	s.full()
	s.mu.Unlock()
	go s.mover(l)
	// The screen, in two parts that never wait for each other. The reader
	// applies each update to the framebuffer, notes what changed, and asks for
	// the next one at once. The drawer paints what changed since it last drew:
	// on a slow link it paints less often, but always the newest picture, and
	// the server's stream never stalls behind it.
	var lastUpdate atomic.Int64
	lastUpdate.Store(time.Now().UnixNano())
	c.resizeLock = &s.mu
	var dirtyMu sync.Mutex
	var dirty []Rect
	needFull := false
	wake := make(chan struct{}, 1)
	go func() {
		n := 0
		err := c.request(false)
		for {
			t0 := time.Now()
			var changed []Rect
			var resized bool
			if err == nil {
				changed, resized, err = c.next(fb)
			}
			if err != nil {
				glog.printf("connection lost: %v", err)
				l.drop()
				s.setDown(true)
				if c, err = l.redial(redialEvery, redialFor); err != nil {
					quit <- fmt.Errorf("the connection dropped and couldn't be made again: %w", err)
					return
				}
				// The whole screen comes again, but only what differs from
				// the picture still up is drawn.
				s.mu.Lock()
				if c.Width != fb.W || c.Height != fb.H {
					fb.resize(c.Width, c.Height)
					dirtyMu.Lock()
					needFull = true
					dirtyMu.Unlock()
				}
				s.mu.Unlock()
				c.resizeLock = &s.mu
				l.c.Store(c)
				s.setDown(false)
				err = c.request(false)
				continue
			}
			lastUpdate.Store(time.Now().UnixNano())
			if resized {
				err = c.request(false)
			} else {
				err = c.request(true)
			}
			dirtyMu.Lock()
			dirty = append(dirty, changed...)
			needFull = needFull || resized
			dirtyMu.Unlock()
			select {
			case wake <- struct{}{}:
			default:
			}
			n++
			if n <= 10 || n%100 == 0 {
				glog.printf("update %d: %d rects, resized=%v, waited %s", n, len(changed), resized, time.Since(t0).Round(time.Millisecond))
			}
		}
	}()
	go func() {
		tick := time.Now()
		slow := 0
		// Every 2 seconds with drawing, log what went out, to compare with
		// what the link to the viewer can carry.
		winStart, winBytes, winDraws, winRects := time.Now(), 0, 0, 0
		for {
			// With nothing new, use the quiet to sharpen what went out coarse.
			var quiet <-chan time.Time
			s.mu.Lock()
			if s.sharpen.wanted(s) {
				quiet = time.After(100 * time.Millisecond)
			}
			s.mu.Unlock()
			select {
			case <-wake:
			case <-quiet:
				s.mu.Lock()
				s.sharpen.step(s, time.Now())
				s.mu.Unlock()
				continue
			}
			dirtyMu.Lock()
			rects, full := dirty, needFull
			dirty, needFull = nil, false
			dirtyMu.Unlock()
			t0 := time.Now()
			s.mu.Lock()
			sent0 := s.bytesSent
			switch {
			case full:
				s.full()
			case len(rects) > 0:
				s.patch(rects)
			}
			if time.Since(tick) > time.Second {
				s.status()
				tick = time.Now()
			}
			sent := s.bytesSent - sent0
			d := time.Since(t0)
			winBytes += sent
			winDraws++
			winRects += len(rects)
			if el := time.Since(winStart); el >= 2*time.Second {
				glog.printf("out: %d KB/s, %d draws/s, %d rects, %d× (%dx%d drawn)",
					int(float64(winBytes)/1024/el.Seconds()), int(float64(winDraws)/el.Seconds()+0.5), winRects, s.density, s.rW, s.rH)
				winStart, winBytes, winDraws, winRects = time.Now(), 0, 0, 0
			}
			// Drawing is slow when the link to the screen you're looking at
			// can't keep up: after a few slow draws in a row, draw at the
			// pane's point size, a quarter of the data.
			if d > 250*time.Millisecond {
				slow++
			} else {
				slow = 0
			}
			if slow >= 3 && s.density > 1 && !s.sharpen.oneX {
				s.density, s.degraded, s.sharpen.wasSlow = 1, true, true
				glog.printf("drawing is slow (%s for %d KB): switching to 1×", d.Round(time.Millisecond), sent/1024)
				s.show()
				slow = 0
			}
			s.mu.Unlock()
			// A few draws a second at most; changes meanwhile pile up and
			// go out together, newest picture only.
			time.Sleep(time.Second/maxDraws - min(time.Second/maxDraws, time.Since(t0)))
			if d > 250*time.Millisecond {
				glog.printf("slow draw: %d rects, %d KB in %s", len(rects), sent/1024, d.Round(time.Millisecond))
			}
		}
	}()
	for {
		select {
		case err := <-quit:
			return err
		case <-time.After(5 * time.Second):
			if l.c.Load() == nil {
				continue
			}
			if last := time.Unix(0, lastUpdate.Load()); time.Since(last) > 5*time.Second {
				glog.printf("no update for %s", time.Since(last).Round(time.Second))
			}
		case <-winch:
			s.mu.Lock()
			s.full()
			s.mu.Unlock()
		}
	}
}
