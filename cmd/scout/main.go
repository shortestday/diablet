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

type cliModelsResponse struct {
	DefaultModel    string `json:"default_model"`
	DefaultThinking string `json:"default_thinking"`
	Models          []struct {
		Model          string   `json:"model"`
		ContextWindow  int      `json:"context_window"`
		Vision         bool     `json:"vision"`
		ThinkingLevels []string `json:"thinking_levels"`
		Default        bool     `json:"default"`
	} `json:"models"`
	Error string `json:"error"`
}

func usage() {
	fmt.Fprintln(os.Stderr, `Usage: scout [--model <model>] [--thinking <level>] [--project <path>] [--max-steps <N>] [--timeout <sec>] "<instruction>"
       scout --models [--all]
Example: cat log.txt | scout --model glm-5.3-flash --thinking low "summarize the critical errors"`)
}

type cliFlags struct {
	sockPath   string
	showHelp   bool
	listModels bool
	listAll    bool
}

func parseArgs(args []string) (req cliRequest, flags cliFlags, err error) {
	flags.sockPath = strings.TrimSpace(os.Getenv("SCOUT_SOCK"))
	if flags.sockPath == "" {
		flags.sockPath = defaultSocketPath
	}

	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if a == "-h" || a == "--help" {
			flags.showHelp = true
			return req, flags, nil
		}
		if a == "--models" || a == "--list-models" {
			flags.listModels = true
			continue
		}
		if a == "--all" {
			flags.listAll = true
			continue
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
				return req, flags, e
			}
			req.Model = strings.TrimSpace(v)
		case "--thinking", "-t":
			v, e := needVal()
			if e != nil {
				return req, flags, e
			}
			req.ThinkingLevel = strings.TrimSpace(v)
		case "--project", "-p":
			v, e := needVal()
			if e != nil {
				return req, flags, e
			}
			req.ProjectPath = strings.TrimSpace(v)
		case "--max-steps":
			v, e := needVal()
			if e != nil {
				return req, flags, e
			}
			n, e := strconv.Atoi(strings.TrimSpace(v))
			if e != nil || n <= 0 {
				return req, flags, fmt.Errorf("--max-steps must be a positive integer: %q", v)
			}
			req.MaxSteps = n
		case "--timeout":
			v, e := needVal()
			if e != nil {
				return req, flags, e
			}
			n, e := strconv.Atoi(strings.TrimSpace(v))
			if e != nil || n <= 0 {
				return req, flags, fmt.Errorf("--timeout must be a positive integer: %q", v)
			}
			req.TimeoutSec = n
		case "--socket":
			v, e := needVal()
			if e != nil {
				return req, flags, e
			}
			flags.sockPath = strings.TrimSpace(v)
		default:
			if strings.HasPrefix(a, "-") && a != "-" {
				return req, flags, fmt.Errorf("unknown option: %s", a)
			}
			positional = append(positional, a)
		}
	}

	req.Prompt = strings.TrimSpace(strings.Join(positional, " "))
	return req, flags, nil
}

func formatCompactCtx(n int) string {
	if n >= 1000000 {
		if n%1000000 == 0 {
			return fmt.Sprintf("%dM", n/1000000)
		}
		return fmt.Sprintf("%.1fM", float64(n)/1000000)
	}
	if n >= 1000 {
		return fmt.Sprintf("%dk", n/1000)
	}
	return strconv.Itoa(n)
}

func printAvailableModels(sockPath string, includeAll bool) {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", sockPath)
			},
		},
		Timeout: 10 * time.Second,
	}
	urlStr := "http://unix/models"
	if includeAll {
		urlStr += "?all=1"
	}
	resp, err := client.Get(urlStr)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "scout: socket %s unavailable\n", sockPath)
		} else {
			fmt.Fprintf(os.Stderr, "scout: error connecting to %s: %v\n", sockPath, err)
		}
		os.Exit(1)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		fmt.Fprintf(os.Stderr, "scout: error reading models: %v\n", err)
		os.Exit(1)
	}
	var parsed cliModelsResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		fmt.Fprintf(os.Stderr, "scout: invalid response: %v\n", err)
		os.Exit(1)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(parsed.Error)
		if msg == "" {
			msg = resp.Status
		}
		fmt.Fprintf(os.Stderr, "scout: %s\n", msg)
		os.Exit(1)
	}
	fmt.Printf("default: %s (thinking: %s)\n", parsed.DefaultModel, parsed.DefaultThinking)
	for _, m := range parsed.Models {
		var tags []string
		if m.Default {
			tags = append(tags, "default")
		}
		if m.ContextWindow > 0 {
			tags = append(tags, "ctx: "+formatCompactCtx(m.ContextWindow))
		}
		if m.Vision {
			tags = append(tags, "vision")
		}
		if len(m.ThinkingLevels) > 0 {
			tags = append(tags, "thinking: auto|"+strings.Join(m.ThinkingLevels, "|"))
		} else {
			tags = append(tags, "thinking: none")
		}
		fmt.Printf("- %s [%s]\n", m.Model, strings.Join(tags, ", "))
	}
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
	req, flags, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "scout: %v\n", err)
		os.Exit(2)
	}
	if flags.showHelp {
		usage()
		os.Exit(0)
	}
	if flags.listModels {
		printAvailableModels(flags.sockPath, flags.listAll)
		return
	}
	sockPath := flags.sockPath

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
