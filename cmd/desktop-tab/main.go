package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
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

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("desktop-tab", flag.ContinueOnError)
	sock := strings.TrimSpace(os.Getenv("SCOUT_SOCK"))
	if sock == "" {
		sock = "/tmp/diablet-scout.sock"
	}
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
	client := http.Client{Timeout: 12 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}
	defer client.CloseIdleConnections()
	res, err := client.Get("http://unix/desktop-tab?want=" + want)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		return fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(msg)))
	}
	var tab desktop.Reply
	if err := json.NewDecoder(io.LimitReader(res.Body, desktop.MaxBody)).Decode(&tab); err != nil {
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
