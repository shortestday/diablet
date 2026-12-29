// Package desktop defines the read-only wire format shared by the server and clients.
package desktop

import "unicode/utf8"

const (
	MaxText = 128 << 10
	MaxPNG  = 5 << 20
	MaxBody = 8 << 20

	TabOff      = "tab sharing is OFF"
	TerminalOff = "terminal sharing is OFF"
	NoTerminal  = "no active terminal tab"
)

type Read struct {
	ID   string `json:"id"`
	Want string `json:"want"`
}

type Reply struct {
	ID         string `json:"id,omitempty"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	Text       string `json:"text"`
	Screenshot []byte `json:"screenshot_b64,omitempty"`
	Error      string `json:"error,omitempty"`
}

func ValidWant(want string) bool {
	return want == "text" || want == "screenshot" || want == "terminal"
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
