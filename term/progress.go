package term

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

// DefaultSpinnerDelay is the grace delay before showing TTY progress output.
const DefaultSpinnerDelay = 500 * time.Millisecond

const defaultSpinnerInterval = 80 * time.Millisecond

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// SpinnerOptions configures Spinner and Status progress indicators.
//
//exhaustruct:optional
type SpinnerOptions struct {
	Quiet    bool
	Delay    time.Duration
	Interval time.Duration
}

// Spinner renders an animated single-line progress indicator on a TTY stderr after a delay.
type Spinner struct {
	line *progressLine
}

// Status renders a single-line status indicator on a TTY stderr after a delay.
type Status struct {
	line  *progressLine
	w     io.Writer
	quiet bool
}

type progressLine struct {
	mu       sync.Mutex
	w        io.Writer
	msg      string
	drawn    bool
	frames   []string
	interval time.Duration
	stopCh   chan struct{}
	doneCh   chan struct{}
	updateCh chan struct{}
	stopOnce sync.Once
}

// NewSpinner starts a delayed TTY-only spinner on stderr. Passing Delay < 0 starts immediately;
// Delay == 0 uses DefaultSpinnerDelay (500ms).
func NewSpinner(
	ctx context.Context,
	stderr io.Writer,
	msg string,
	opts SpinnerOptions,
) *Spinner {
	return &Spinner{
		line: newProgressLine(ctx, stderr, msg, opts, spinnerFrames),
	}
}

// Update changes the spinner message safely while active.
func (s *Spinner) Update(msg string) {
	if s == nil {
		return
	}

	s.line.update(msg)
}

// Stop halts the spinner, clears any drawn line, and waits for its background goroutine to exit.
func (s *Spinner) Stop() {
	if s == nil {
		return
	}

	s.line.stop()
}

// NewStatus starts a delayed TTY-only status line on stderr. Passing Delay < 0 starts immediately;
// Delay == 0 uses DefaultSpinnerDelay (500ms).
func NewStatus(
	ctx context.Context,
	stderr io.Writer,
	msg string,
	opts SpinnerOptions,
) *Status {
	return &Status{
		line:  newProgressLine(ctx, stderr, msg, opts, nil),
		w:     stderr,
		quiet: opts.Quiet,
	}
}

// Update changes the status message safely while active.
func (s *Status) Update(msg string) {
	if s == nil {
		return
	}

	s.line.update(msg)
}

// Done stops the status indicator and, when stderr is an active non-quiet TTY and summary is
// non-empty, prints summary as a completed line.
func (s *Status) Done(summary string) {
	if s == nil {
		return
	}

	s.line.stop()

	clean := sanitizeProgressText(summary)
	if clean == "" || !canRenderProgress(s.w, s.quiet) {
		return
	}

	_, _ = io.WriteString(s.w, "\r\x1b[2K"+clean+"\n")
	flushWriter(s.w)
}

// Stop halts the status indicator and clears any drawn line.
func (s *Status) Stop() {
	if s == nil {
		return
	}

	s.line.stop()
}

// Statusf writes a single sanitized status line to stderr when stderr is a non-quiet TTY.
func Statusf(stderr io.Writer, quiet bool, format string, args ...any) {
	if !canRenderProgress(stderr, quiet) {
		return
	}

	msg := sanitizeProgressText(fmt.Sprintf(format, args...))
	if msg == "" {
		return
	}

	_, _ = io.WriteString(stderr, msg+"\n")
	flushWriter(stderr)
}

func newProgressLine(
	ctx context.Context,
	stderr io.Writer,
	msg string,
	opts SpinnerOptions,
	frames []string,
) *progressLine {
	if !canRenderProgress(stderr, opts.Quiet) {
		return nil
	}

	delay := opts.Delay
	if delay == 0 {
		delay = DefaultSpinnerDelay
	} else if delay < 0 {
		delay = 0
	}

	interval := opts.Interval
	if interval <= 0 {
		interval = defaultSpinnerInterval
	}

	p := &progressLine{
		mu:       sync.Mutex{},
		w:        stderr,
		msg:      sanitizeProgressText(msg),
		drawn:    false,
		frames:   frames,
		interval: interval,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
		updateCh: make(chan struct{}, 1),
		stopOnce: sync.Once{},
	}

	go p.run(ctx, delay)

	return p
}

func (p *progressLine) update(msg string) {
	if p == nil {
		return
	}

	p.mu.Lock()
	p.msg = sanitizeProgressText(msg)
	p.mu.Unlock()

	select {
	case p.updateCh <- struct{}{}:
	default:
	}
}

func (p *progressLine) stop() {
	if p == nil {
		return
	}

	p.stopOnce.Do(func() {
		close(p.stopCh)
		<-p.doneCh
	})
}

func (p *progressLine) run(ctx context.Context, delay time.Duration) {
	defer close(p.doneCh)

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	if delay > 0 {
		timer := time.NewTimer(delay)

		select {
		case <-p.stopCh:
			timer.Stop()
			return
		case <-ctxDone:
			timer.Stop()
			return
		case <-timer.C:
		}
	} else {
		select {
		case <-p.stopCh:
			return
		case <-ctxDone:
			return
		default:
		}
	}

	var (
		resizeCtx    context.Context
		cancelResize context.CancelFunc
	)

	if ctx != nil {
		resizeCtx, cancelResize = context.WithCancel(ctx)
	} else {
		resizeCtx, cancelResize = context.WithCancel(context.Background())
	}

	defer cancelResize()

	stopResize := WatchResize(resizeCtx, p.w, func(_ int, _ int) {
		select {
		case p.updateCh <- struct{}{}:
		default:
		}
	})
	defer stopResize()

	p.renderFrame(0)

	if len(p.frames) == 0 {
		p.waitStatusLoop(ctxDone)
		return
	}

	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	frame := 1

	for {
		select {
		case <-p.stopCh:
			p.clear()
			return
		case <-ctxDone:
			p.clear()
			return
		case <-p.updateCh:
			p.renderFrame(frame)
		case <-ticker.C:
			p.renderFrame(frame)
			frame = (frame + 1) % len(p.frames)
		}
	}
}

func (p *progressLine) waitStatusLoop(ctxDone <-chan struct{}) {
	for {
		select {
		case <-p.stopCh:
			p.clear()
			return
		case <-ctxDone:
			p.clear()
			return
		case <-p.updateCh:
			p.renderFrame(0)
		}
	}
}

func (p *progressLine) renderFrame(frame int) {
	p.mu.Lock()
	msg := p.msg
	p.drawn = true
	p.mu.Unlock()

	var text string

	if len(p.frames) > 0 {
		glyph := p.frames[frame%len(p.frames)]
		if msg != "" {
			text = glyph + " " + msg
		} else {
			text = glyph
		}
	} else {
		text = msg
	}

	if maxCols := Width(p.w, 0); maxCols > 1 {
		limit := maxCols - 1
		if ansi.StringWidth(text) > limit {
			text = ansi.Truncate(text, limit, "…")
		}
	}

	_, _ = io.WriteString(p.w, "\r\x1b[2K"+text)
	flushWriter(p.w)
}

func (p *progressLine) clear() {
	p.mu.Lock()
	drawn := p.drawn
	p.mu.Unlock()

	if !drawn {
		return
	}

	_, _ = io.WriteString(p.w, "\r\x1b[2K")
	flushWriter(p.w)
}

func canRenderProgress(w io.Writer, quiet bool) bool {
	if quiet || w == nil || os.Getenv("TERM") == "dumb" {
		return false
	}

	return IsTerminal(w)
}

func sanitizeProgressText(s string) string {
	var b strings.Builder
	b.Grow(len(s))

	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' {
			b.WriteByte(' ')
			continue
		}

		if r < ' ' || r == 0x7f || (r >= 0x80 && r <= 0x9f) || isBidiControl(r) {
			continue
		}

		if unicode.IsControl(r) {
			continue
		}

		b.WriteRune(r)
	}

	return strings.TrimSpace(b.String())
}

func isBidiControl(r rune) bool {
	return r == 0x061c || r == 0x200e || r == 0x200f ||
		(r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
}
