package progress

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"golang.org/x/term"
)

// RedrawEvery is how often the live line is redrawn on a terminal (about
// five times a second: smooth to read, cheap to draw).
const RedrawEvery = 200 * time.Millisecond

// PlainEvery is how often mode Always writes a plain line when the output
// is not a terminal.
const PlainEvery = 10 * time.Second

// clearLine returns the cursor to the start of the line and erases it.
const clearLine = "\r\x1b[K"

// IsTerminal reports whether w is a terminal (an *os.File on a tty).
func IsTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}

	return term.IsTerminal(int(f.Fd()))
}

// Reporter draws a Meter's line on w while a transfer runs. Create it
// with Start and always call Stop.
type Reporter struct {
	w     io.Writer
	m     *Meter
	live  bool // redraw in place with \r (a terminal)
	every time.Duration
	now   func() time.Time

	mu    sync.Mutex
	drawn bool // a live line is on screen
	stop  chan struct{}
	done  chan struct{}
}

// Start begins reporting m on w as mode and tty say:
//
//	mode    tty      non-tty
//	Auto    live     nothing
//	Always  live     a plain line every PlainEvery
//	Never   nothing  nothing
func Start(w io.Writer, m *Meter, mode Mode, tty bool) *Reporter {
	return start(w, m, mode, tty, RedrawEvery, PlainEvery)
}

// start is Start with the two intervals named (tests shorten them).
func start(w io.Writer, m *Meter, mode Mode, tty bool, redraw, plain time.Duration) *Reporter {
	r := &Reporter{w: w, m: m, now: time.Now}
	switch {
	case mode == Never:
		return r
	case tty:
		r.live, r.every = true, redraw
	case mode == Always:
		r.every = plain
	default:
		return r
	}

	r.stop, r.done = make(chan struct{}), make(chan struct{})
	go r.loop()
	return r
}

// loop draws on every tick until Stop.
func (r *Reporter) loop() {
	defer close(r.done)
	t := time.NewTicker(r.every)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-t.C:
			r.draw()
		}
	}
}

// draw writes the current line: in place on a terminal, else as a line.
func (r *Reporter) draw() {
	line := r.m.Snapshot(r.now()).Line()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.live {
		fmt.Fprintln(r.w, line)
		return
	}

	fmt.Fprint(r.w, clearLine+line)
	r.drawn = true
}

// Printf writes a whole line above the live one (the next tick redraws
// the live line under it).
func (r *Reporter) Printf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearLocked()
	fmt.Fprintf(r.w, format, args...)
}

// Stop ends the reporting and erases the live line, so the caller's
// summary starts on a clean line. Stop is safe to call more than once.
func (r *Reporter) Stop() {
	if r.stop == nil {
		return
	}

	select {
	case <-r.stop:
	default:
		close(r.stop)
	}

	<-r.done
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearLocked()
}

// clearLocked erases a drawn live line; r.mu is held.
func (r *Reporter) clearLocked() {
	if !r.drawn {
		return
	}

	fmt.Fprint(r.w, clearLine)
	r.drawn = false
}
