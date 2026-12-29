package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"diablet/internal/desktop"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "desktop-term:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("desktop-term", flag.ContinueOnError)
	sock := flags.String("socket", desktop.SocketPath(), "scout Unix socket")
	raw := flags.Bool("json", false, "print JSON")
	lines := flags.Int("lines", 0, "show the last N lines (0 for all)")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *lines < 0 {
		return errors.New("usage: desktop-term [--socket path] [--json] [--lines N]")
	}
	term, err := desktop.Fetch(*sock, "terminal")
	if err != nil {
		return err
	}
	if *lines > 0 {
		parts := strings.Split(strings.TrimSuffix(term.Text, "\n"), "\n")
		term.Text = strings.Join(parts[max(0, len(parts)-*lines):], "\n")
	}
	if *raw {
		return json.NewEncoder(out).Encode(term)
	}
	_, err = fmt.Fprintf(out, "Terminal: %s\n\n%s\n", term.Title, term.Text)
	return err
}
