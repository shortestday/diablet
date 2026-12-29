package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"diablet/internal/desktop"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "desktop-tab:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("desktop-tab", flag.ContinueOnError)
	sock := desktop.SocketPath()
	flags.StringVar(&sock, "socket", sock, "scout Unix socket")
	raw := flags.Bool("json", false, "print JSON")
	path := flags.String("screenshot", "", "save active tab as PNG")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || (*raw && *path != "") {
		return errors.New("usage: desktop-tab [--socket path] [--json | --screenshot path.png]")
	}
	want := "text"
	if *path != "" {
		want = "screenshot"
	}
	tab, err := desktop.Fetch(sock, want)
	if err != nil {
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
