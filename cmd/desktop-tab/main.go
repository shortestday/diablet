package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"diablet/internal/desktop"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "desktop-tab:", err)
		os.Exit(1)
	}
}

const usage = `Usage: desktop-tab [--socket path] [--json | --screenshot path.png]
       desktop-tab COMMAND [--json] [--socket path]

Share tab (read-only):
  snapshot [--interactive] [--selector CSS]   semantic view with [ref=eN]
Control tab:
  click @eN | check @eN | uncheck @eN
  fill @eN (TEXT | --stdin) | select @eN VALUE
  press KEY         Enter Space Tab Escape Backspace ArrowDown ArrowUp ArrowLeft ArrowRight
  scroll up|down|top|bottom [px]              default 600
  goto http(s)://HOST/... | back | reload
  wait [--text STR] [--selector CSS] [--timeout SEC]   0.1–15 seconds, default 5
`

func run(args []string, out io.Writer) error {
	return execute(args, os.Stdin, out)
}

func execute(args []string, in io.Reader, out io.Writer) error {
	flags := flag.NewFlagSet("desktop-tab", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() { fmt.Fprint(out, usage) }
	sock := flags.String("socket", desktop.SocketPath(), "scout Unix socket")
	raw := flags.Bool("json", false, "print JSON")
	path := flags.String("screenshot", "", "save active tab as PNG")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	var tab desktop.Reply
	var err error
	if flags.NArg() == 0 {
		want := "text"
		if *path != "" {
			if *raw {
				return errors.New(usage)
			}
			want = "screenshot"
		}
		tab, err = desktop.Fetch(*sock, want)
	} else {
		req, parseErr := command(flags, flags.Args(), in)
		if parseErr == flag.ErrHelp {
			return nil
		}
		if parseErr != nil {
			return parseErr
		}
		if *path != "" {
			return errors.New(usage)
		}
		tab, err = desktop.Act(*sock, req)
	}
	if err != nil {
		if *raw && tab.ErrorCode != "" {
			_ = json.NewEncoder(out).Encode(tab)
		}
		return err
	}
	switch {
	case *raw:
		return json.NewEncoder(out).Encode(tab)
	case *path != "":
		if len(tab.Screenshot) == 0 || len(tab.Screenshot) > desktop.MaxPNG {
			return errors.New("missing or oversized screenshot")
		}
		if err := os.WriteFile(*path, tab.Screenshot, 0600); err != nil {
			return err
		}
		fmt.Fprintln(out, "DIABLET_IMAGE:"+*path)
	default:
		fmt.Fprintf(out, "URL: %s\nTitle: %s\n\n%s\n", tab.URL, tab.Title, tab.Text)
	}
	return nil
}

func command(flags *flag.FlagSet, args []string, in io.Reader) (desktop.Request, error) {
	req := desktop.Request{Want: args[0]}
	var stdin bool
	switch req.Want {
	case "snapshot":
		flags.BoolVar(&req.Interactive, "interactive", false, "controls, headings and notices")
		flags.StringVar(&req.Selector, "selector", "", "snapshot root")
	case "wait":
		flags.StringVar(&req.Selector, "selector", "", "visible element")
		flags.StringVar(&req.Value, "text", "", "visible text")
		flags.Func("timeout", "seconds", func(s string) error {
			d, err := time.ParseDuration(s + "s")
			if err != nil || d < 100*time.Millisecond || d > 15*time.Second {
				return errors.New("expected 0.1..15 seconds")
			}
			req.TimeoutMS = int(d.Milliseconds())
			return nil
		})
	case "fill":
		flags.BoolVar(&stdin, "stdin", false, "read text from stdin")
	}
	// FlagSet stops at each positional argument. Resume for trailing flags,
	// but preserve everything following an explicit -- literally.
	var pos []string
	for rest := args[1:]; len(rest) > 0; {
		if err := flags.Parse(rest); err != nil {
			return req, err
		}
		n := len(rest) - flags.NArg()
		if n > 0 && rest[n-1] == "--" {
			pos = append(pos, flags.Args()...)
			break
		}
		if flags.NArg() == 0 {
			break
		}
		pos = append(pos, flags.Arg(0))
		rest = flags.Args()[1:]
	}
	bad := errors.New("invalid arguments; see desktop-tab --help")
	switch req.Want {
	case "snapshot", "back", "reload", "wait":
		if len(pos) != 0 {
			return req, bad
		}
	case "goto", "press":
		if len(pos) != 1 {
			return req, bad
		}
		if req.Want == "goto" {
			req.URL = pos[0]
		} else {
			req.Key = pos[0]
		}
	case "scroll":
		if len(pos) < 1 || len(pos) > 2 {
			return req, bad
		}
		req.Direction = pos[0]
		if len(pos) == 2 {
			amount, err := strconv.Atoi(pos[1])
			if err != nil {
				return req, bad
			}
			req.Amount = amount
		}
	case "click", "fill", "select", "check", "uncheck":
		if len(pos) == 0 {
			return req, bad
		}
		req.Ref = strings.TrimPrefix(pos[0], "@")
		if stdin {
			if len(pos) != 1 {
				return req, bad
			}
			data, err := io.ReadAll(io.LimitReader(in, desktop.MaxValue+1))
			if err != nil {
				return req, err
			}
			req.Value = string(data)
		} else if req.Want == "fill" || req.Want == "select" {
			if len(pos) != 2 {
				return req, bad
			}
			req.Value = pos[1]
		} else if len(pos) != 1 {
			return req, bad
		}
	default:
		return req, bad
	}
	return req, desktop.Validate(req)
}
