// Package desktop defines the wire format shared by the server and desktop clients.
package desktop

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	MaxPending = 8
	MaxText    = 128 << 10
	MaxPNG     = 5 << 20
	MaxBody    = 8 << 20
	MaxValue   = 65536
	MaxRequest = 512 << 10 // includes worst-case JSON escaping and SSE framing

	TabOff      = "tab sharing is OFF"
	ControlOff  = "tab control is OFF"
	TerminalOff = "terminal sharing is OFF"
	NoTerminal  = "no active terminal tab"
)

type Request struct {
	ID          string `json:"id"`
	Want        string `json:"want"`
	Interactive bool   `json:"interactive,omitempty"`
	Selector    string `json:"selector,omitempty"`
	Ref         string `json:"ref,omitempty"`
	Value       string `json:"value,omitempty"`
	Key         string `json:"key,omitempty"`
	Direction   string `json:"direction,omitempty"`
	Amount      int    `json:"amount,omitempty"`
	URL         string `json:"url,omitempty"`
	TimeoutMS   int    `json:"timeout_ms,omitempty"`
}

type Read = Request // legacy event: read

type Reply struct {
	ID         string `json:"id,omitempty"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	Text       string `json:"text"`
	Screenshot []byte `json:"screenshot_b64,omitempty"`
	Error      string `json:"error,omitempty"`
	ErrorCode  string `json:"error_code,omitempty"`
}

// Keep the GET endpoint restricted to the original reads.
func ValidWant(want string) bool {
	return want == "text" || want == "screenshot" || want == "terminal"
}

var refPattern = regexp.MustCompile(`^e[1-9][0-9]{0,4}$`)

// Validate checks the wire form at both ends. Consume only the fields each
// operation understands, so a read cannot carry action parameters.
func Validate(r Request) error {
	if len(r.Selector) > 512 || len(r.Value) > MaxValue || !utf8.ValidString(r.Value) || !utf8.ValidString(r.Selector) {
		return errors.New("invalid or oversized selector (512 bytes) or value (65536 bytes)")
	}
	switch r.Want {
	case "text", "screenshot", "terminal", "back", "reload":
	case "snapshot":
		r.Interactive, r.Selector = false, ""
	case "click", "fill", "select", "check", "uncheck":
		if !refPattern.MatchString(r.Ref) {
			return errors.New("expected ref e1..e99999")
		}
		r.Ref = ""
		if r.Want == "fill" || r.Want == "select" {
			r.Value = ""
		}
	case "press":
		switch r.Key {
		case "Enter", "Space", "Tab", "Escape", "Backspace", "ArrowDown", "ArrowUp", "ArrowLeft", "ArrowRight":
			r.Key = ""
		default:
			return errors.New("unsupported key")
		}
	case "scroll":
		switch r.Direction {
		case "up", "down", "top", "bottom":
			r.Direction = ""
		default:
			return errors.New("expected scroll direction up, down, top or bottom")
		}
		if r.Amount < 0 || r.Amount > 20000 {
			return errors.New("expected scroll amount 0..20000")
		}
		r.Amount = 0
	case "goto":
		u, err := url.Parse(r.URL)
		if err != nil || len(r.URL) > 4096 || !utf8.ValidString(r.URL) || strings.IndexFunc(r.URL, unicode.IsControl) >= 0 ||
			(u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
			return errors.New("expected http(s) URL with a host (max 4096 bytes)")
		}
		r.URL = ""
	case "wait":
		if r.TimeoutMS != 0 && (r.TimeoutMS < 100 || r.TimeoutMS > 15000) {
			return errors.New("expected timeout 100..15000 ms")
		}
		r.TimeoutMS, r.Selector, r.Value = 0, "", ""
	default:
		return errors.New("unknown desktop operation")
	}
	r.ID, r.Want = "", ""
	if r != (Request{}) {
		return errors.New("unexpected desktop request parameters")
	}
	return nil
}

func (r Request) Timeout() time.Duration {
	if r.Want != "wait" {
		return 10 * time.Second
	}
	ms := r.TimeoutMS
	if ms == 0 {
		ms = 5000
	}
	return time.Duration(min(ms, 15000))*time.Millisecond + 3*time.Second
}

// LimitText keeps the beginning of a page but the latest output of a terminal.
// Both the JSON decoder and the native views supply valid UTF-8.
func LimitText(want, text string) string {
	if len(text) <= MaxText {
		return text
	}
	if want == "terminal" {
		i := len(text) - MaxText
		for !utf8.RuneStart(text[i]) {
			i++
		}
		return text[i:]
	}
	i := MaxText
	for !utf8.RuneStart(text[i]) {
		i--
	}
	return text[:i]
}
