package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const maxBashLog = 8 << 20

func (s *Server) outputDir() string {
	return filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "outputs")
}

// Small outputs remain inline in JSONL. Above the threshold, a single log file
// is opened while the true tail is preserved in a ring buffer.
type bashCapture struct {
	head       []byte
	tail       []byte
	pos, total int
	file       *os.File
	fileErr    error
}

func (c *bashCapture) write(dir string, b []byte) {
	const half = maxToolOutputBytes / 2
	if c.total+len(b) <= maxToolOutputBytes {
		c.head = append(c.head, b...)
		c.total += len(b)
		return
	}
	if c.total <= maxToolOutputBytes {
		c.file, c.fileErr = os.CreateTemp(dir, "bash-*.log")
		if c.fileErr == nil {
			_, c.fileErr = c.file.Write(c.head)
		}
		c.tail = make([]byte, half)
		if len(c.head) < half {
			n := half - len(c.head)
			c.head = append(c.head, b[:n]...)
		}
		c.pos = copy(c.tail, c.head[half:]) % half
		c.head = c.head[:half]
	}
	if c.fileErr == nil && c.total < maxBashLog {
		_, c.fileErr = c.file.Write(b[:min(len(b), maxBashLog-c.total)])
	}
	c.total += len(b)
	if len(b) >= half {
		copy(c.tail, b[len(b)-half:])
		c.pos = 0
		return
	}
	n := copy(c.tail[c.pos:], b)
	copy(c.tail, b[n:])
	c.pos = (c.pos + len(b)) % half
}

func (s *Server) finishOutput(c *bashCapture) (string, int) {
	if c.total <= maxToolOutputBytes {
		return string(c.head), 0
	}
	var note string
	if c.file != nil {
		if s.dropPrivilegesEnabled() && c.fileErr == nil {
			c.fileErr = c.file.Chown(int(s.cfg.AgentUID), int(s.cfg.AgentGID))
		}
		if err := c.file.Close(); err != nil {
			c.fileErr = err
		}
		if c.fileErr != nil {
			_ = os.Remove(c.file.Name())
		}
	}
	if c.fileErr != nil {
		note = "Could not save full output."
	} else {
		note = "Full output saved to " + c.file.Name()
		if c.total > maxBashLog {
			note = fmt.Sprintf("First %d bytes saved to %s. Log file reached its size limit.", maxBashLog, c.file.Name())
		}
	}
	head := c.head
	tail := append(c.tail[c.pos:], c.tail[:c.pos]...)
	// Avoid splitting a UTF-8 character at excerpt boundaries.
	for i := 0; i < 3 && len(head) > 0; i++ {
		r, n := utf8.DecodeLastRune(head)
		if r != utf8.RuneError || n != 1 {
			break
		}
		head = head[:len(head)-1]
	}
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	omitted := c.total - len(head) - len(tail)
	// Image markers were already extracted from the full stream.
	lines := bytes.Split(tail, []byte("\n"))
	var end []string
	for _, line := range lines {
		if !bytes.HasPrefix(bytes.TrimSpace(line), []byte(diabletImagePrefix)) {
			end = append(end, string(line))
		}
	}
	return fmt.Sprintf("%s\n[… %d middle bytes omitted …]\n%s\n[%s]", head, omitted, strings.Join(end, "\n"), note), omitted
}
