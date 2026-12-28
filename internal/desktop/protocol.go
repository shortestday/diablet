// Package desktop defines the read-only wire format shared by the server and clients.
package desktop

const (
	MaxText = 128 << 10
	MaxPNG  = 5 << 20
	MaxBody = 8 << 20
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
