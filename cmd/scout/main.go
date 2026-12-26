package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultSocketPath  = "/tmp/diablet-scout.sock"
	maxStdinBytes      = 1 << 20  // 1 MiB
	maxResponseBytes   = 16 << 20 // 16 MiB
	defaultClientWaitS = 930
)

type cliRequest struct {
	Prompt        string `json:"prompt"`
	Model         string `json:"model,omitempty"`
	ThinkingLevel string `json:"thinking_level,omitempty"`
	ProjectPath   string `json:"project_path,omitempty"`
	MaxSteps      int    `json:"max_steps,omitempty"`
	TimeoutSec    int    `json:"timeout_sec,omitempty"`
}

type cliResponse struct {
	ID         string `json:"id"`
	Response   string `json:"response"`
	Model      string `json:"model"`
	Steps      int    `json:"steps"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error"`
}

func usage() {
	fmt.Fprintln(os.Stderr, `Usage: scout [--model <model>] [--thinking <level>] [--project <path>] [--max-steps <N>] [--timeout <sec>] "<instruction>"
Example: cat log.txt | scout --model glm-5.3-flash --thinking low "summarize the critical errors"`)
}

func parseArgs(args []string) (req cliRequest, sockPath string, showHelp bool, err error) {
	sockPath = strings.TrimSpace(os.Getenv("SCOUT_SOCK"))
	if sockPath == "" {
		sockPath = defaultSocketPath
	}

	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if a == "-h" || a == "--help" {
			return req, sockPath, true, nil
		}

		var name, val string
		hasEq := false
		if strings.HasPrefix(a, "--") {
			if eq := strings.IndexByte(a, '='); eq >= 0 {
				name = a[:eq]
				val = a[eq+1:]
				hasEq = true
			} else {
				name = a
			}
		} else if strings.HasPrefix(a, "-") && len(a) > 1 {
			name = a
		}

		needVal := func() (string, error) {
			if hasEq {
				return val, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("missing value for %s", name)
			}
			i++
			return args[i], nil
		}

		switch name {
		case "--model", "-m":
			v, e := needVal()
			if e != nil {
				return req, sockPath, false, e
			}
			req.Model = strings.TrimSpace(v)
		case "--thinking", "-t":
			v, e := needVal()
			if e != nil {
				return req, sockPath, false, e
			}
			req.ThinkingLevel = strings.TrimSpace(v)
		case "--project", "-p":
			v, e := needVal()
			if e != nil {
				return req, sockPath, false, e
			}
			req.ProjectPath = strings.TrimSpace(v)
		case "--max-steps":
			v, e := needVal()
			if e != nil {
				return req, sockPath, false, e
			}
			n, e := strconv.Atoi(strings.TrimSpace(v))
			if e != nil || n <= 0 {
				return req, sockPath, false, fmt.Errorf("--max-steps must be a positive integer: %q", v)
			}
			req.MaxSteps = n
		case "--timeout":
			v, e := needVal()
			if e != nil {
				return req, sockPath, false, e
			}
			n, e := strconv.Atoi(strings.TrimSpace(v))
			if e != nil || n <= 0 {
				return req, sockPath, false, fmt.Errorf("--timeout must be a positive integer: %q", v)
			}
			req.TimeoutSec = n
		case "--socket":
			v, e := needVal()
			if e != nil {
				return req, sockPath, false, e
			}
			sockPath = strings.TrimSpace(v)
		default:
			if strings.HasPrefix(a, "-") && a != "-" {
				return req, sockPath, false, fmt.Errorf("unknown option: %s", a)
			}
			positional = append(positional, a)
		}
	}

	req.Prompt = strings.TrimSpace(strings.Join(positional, " "))
	return req, sockPath, false, nil
}

func readPipedStdin() (string, error) {
	info, err := os.Stdin.Stat()
	if err != nil {
		return "", nil
	}
	if (info.Mode() & os.ModeCharDevice) != 0 {
		return "", nil
	}
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxStdinBytes+1))
	if err != nil {
		return "", err
	}
	truncated := len(data) > maxStdinBytes
	if truncated {
		data = data[:maxStdinBytes]
	}
	text := strings.TrimSpace(string(data))
	if truncated && text != "" {
		text += "\n[... stdin truncated at 1 MiB ...]"
	}
	return text, nil
}

func main() {
	req, sockPath, showHelp, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "scout: %v\n", err)
		os.Exit(2)
	}
	if showHelp {
		usage()
		os.Exit(0)
	}

	stdinText, err := readPipedStdin()
	if err != nil {
		fmt.Fprintf(os.Stderr, "scout: error reading stdin: %v\n", err)
		os.Exit(1)
	}

	switch {
	case req.Prompt != "" && stdinText != "":
		req.Prompt = req.Prompt + "\n\n<stdin>\n" + stdinText + "\n</stdin>"
	case req.Prompt == "" && stdinText != "":
		req.Prompt = stdinText
	case req.Prompt == "" && stdinText == "":
		usage()
		os.Exit(2)
	}

	payload, err := json.Marshal(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "scout: error serializing request: %v\n", err)
		os.Exit(1)
	}

	clientTimeoutSec := defaultClientWaitS
	if req.TimeoutSec > 0 && req.TimeoutSec+30 > clientTimeoutSec {
		clientTimeoutSec = req.TimeoutSec + 30
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", sockPath)
			},
		},
		Timeout: time.Duration(clientTimeoutSec) * time.Second,
	}

	httpReq, err := http.NewRequest(http.MethodPost, "http://unix/scout", bytes.NewReader(payload))
	if err != nil {
		fmt.Fprintf(os.Stderr, "scout: error creating request: %v\n", err)
		os.Exit(1)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if depth := strings.TrimSpace(os.Getenv("DIABLET_SCOUT_DEPTH")); depth != "" {
		httpReq.Header.Set("X-Diablet-Scout-Depth", depth)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "scout: socket %s unavailable\n", sockPath)
		} else {
			fmt.Fprintf(os.Stderr, "scout: error connecting to %s: %v\n", sockPath, err)
		}
		os.Exit(1)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		fmt.Fprintf(os.Stderr, "scout: error reading response: %v\n", err)
		os.Exit(1)
	}
	if len(body) > maxResponseBytes {
		fmt.Fprintf(os.Stderr, "scout: response exceeded %d byte limit\n", maxResponseBytes)
		os.Exit(1)
	}

	var parsed cliResponse
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(parsed.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		if msg == "" {
			msg = resp.Status
		}
		fmt.Fprintf(os.Stderr, "scout: %s\n", msg)
		os.Exit(1)
	}

	out := parsed.Response
	if out != "" {
		if strings.HasSuffix(out, "\n") {
			fmt.Print(out)
		} else {
			fmt.Println(out)
		}
	}
}
