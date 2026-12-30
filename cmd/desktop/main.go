package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

type terminalPreset struct {
	Name string   `json:"name"`
	Cmd  []string `json:"cmd"`
}

type bookmark struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type config struct {
	ServerURL string           `json:"server_url"`
	Token     string           `json:"token"`
	StartURL  string           `json:"start_url,omitempty"`
	Terminals []terminalPreset `json:"terminals,omitempty"`
	Bookmarks []bookmark       `json:"bookmarks,omitempty"`
}

// Only quoting and escaping have special meaning. There is no shell expansion.
func parseCommand(raw string) ([]string, error) {
	if strings.ContainsRune(raw, 0) {
		return nil, errors.New("command cannot contain NUL")
	}
	argv := []string{}
	var arg strings.Builder
	var quote rune
	var escaped, started bool
	for _, r := range raw {
		switch {
		case escaped:
			arg.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				arg.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
		case unicode.IsSpace(r):
			if started {
				argv = append(argv, arg.String())
				arg.Reset()
				started = false
			}
			continue
		default:
			arg.WriteRune(r)
		}
		started = true // even an empty quoted argument counts
	}
	if escaped {
		return nil, errors.New("unfinished escape at end of command")
	}
	if quote != 0 {
		return nil, errors.New("unclosed quote in command")
	}
	if started {
		argv = append(argv, arg.String())
	}
	if len(argv) > 0 && argv[0] == "" {
		return nil, errors.New("executable cannot be empty")
	}
	return argv, nil
}

func formatCommand(argv []string) string {
	var words []string
	for _, arg := range argv {
		if arg == "" || strings.ContainsAny(arg, `"'\`) || strings.IndexFunc(arg, unicode.IsSpace) >= 0 {
			arg = `"` + strings.ReplaceAll(strings.ReplaceAll(arg, `\`, `\\`), `"`, `\"`) + `"`
		}
		words = append(words, arg)
	}
	return strings.Join(words, " ")
}

func loadConfig(path string) (config, error) {
	var cfg config
	err := readConfig(path, &cfg)
	return cfg, err
}

func readConfig(path string, dst any) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return errors.New("config.json must be a regular file with permissions 0600")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if json.Unmarshal(raw, dst) != nil {
		return errors.New("invalid config.json")
	}
	return nil
}

func saveConfig(path string, cfg any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".config-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(cfg)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (cfg *config) validate() error {
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	cfg.Token = strings.TrimSpace(cfg.Token)
	u, err := url.Parse(cfg.ServerURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || u.Path != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("use an HTTP(S) server origin without credentials or path")
	}
	if cfg.Token == "" || strings.ContainsAny(cfg.Token, "\r\n\x00") {
		return errors.New("missing or invalid token")
	}
	if cfg.StartURL == "" {
		cfg.StartURL = "about:blank"
	}
	if err := cfg.validateTerminals(); err != nil {
		return err
	}
	return cfg.validateBookmarks()
}

// Only pages the browser can open are worth keeping. Repeated URLs keep their
// first entry, so the popover, the star and the file always show the same list.
func (cfg *config) validateBookmarks() error {
	seen := make(map[string]bool, len(cfg.Bookmarks))
	kept := cfg.Bookmarks[:0]
	for _, b := range cfg.Bookmarks {
		// Reject control characters before trimming, so a hidden "\n" cannot
		// ride along inside what later looks like a clean URL.
		if strings.ContainsAny(b.URL, "\r\n\x00") {
			return errors.New("bookmarks need an http(s) URL with a host and a valid name")
		}
		b.Name, b.URL = strings.TrimSpace(b.Name), strings.TrimSpace(b.URL)
		u, err := url.Parse(b.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || strings.ContainsRune(b.Name, 0) {
			return errors.New("bookmarks need an http(s) URL with a host and a valid name")
		}
		if b.Name == "" {
			b.Name = u.Hostname()
		}
		if seen[b.URL] {
			continue
		}
		seen[b.URL] = true
		kept = append(kept, b)
	}
	cfg.Bookmarks = kept
	return nil
}

func (cfg *config) validateTerminals() error {
	if len(cfg.Terminals) == 0 {
		cfg.Terminals = []terminalPreset{{Name: "Local", Cmd: []string{}}}
	}
	for _, preset := range cfg.Terminals {
		if strings.TrimSpace(preset.Name) == "" || strings.ContainsRune(preset.Name, 0) || (len(preset.Cmd) > 0 && preset.Cmd[0] == "") {
			return errors.New("invalid terminal preset name or executable")
		}
		for _, arg := range preset.Cmd {
			if strings.ContainsRune(arg, 0) {
				return errors.New("invalid terminal argument")
			}
		}
	}
	return nil
}

// Only the GTK thread edits this list. Commit the new state after the rename,
// so a failed save leaves the dialog, launch buttons and disk in agreement.
type presetEditor struct {
	path    string
	presets []terminalPreset
}

func (e *presetEditor) save(remove int, name, raw string) error {
	next := config{Terminals: slices.Clone(e.presets)}
	switch {
	case remove == -1:
		name = strings.TrimSpace(name)
		if name == "" || strings.ContainsRune(name, 0) {
			return errors.New("enter a valid preset name")
		}
		for _, p := range e.presets {
			if p.Name == name {
				return errors.New("preset name already in use")
			}
		}
		cmd, err := parseCommand(raw)
		if err != nil {
			return err
		}
		next.Terminals = append(next.Terminals, terminalPreset{Name: name, Cmd: cmd})
	case remove >= 0 && remove < len(e.presets):
		next.Terminals = slices.Delete(next.Terminals, remove, remove+1)
	default:
		return errors.New("invalid preset index")
	}
	if err := next.validateTerminals(); err != nil {
		return err
	}

	// Re-read the file, never the effective config (flags, environment and
	// defaults). Keep even unknown fields and leave absent credentials absent.
	fields := make(map[string]json.RawMessage)
	if err := readConfig(e.path, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("invalid config.json")
	}
	data, err := json.Marshal(next.Terminals)
	if err != nil {
		return err
	}
	fields["terminals"] = data
	if err := saveConfig(e.path, fields); err != nil {
		return err
	}
	e.presets = next.Terminals
	return nil
}

// Only the GTK thread edits this list. Commit the new state after the rename,
// so a failed save leaves the star, the popover and disk in agreement.
type bookmarkEditor struct {
	path      string
	bookmarks []bookmark
}

func (e *bookmarkEditor) save(list []bookmark) error {
	next := config{Bookmarks: list}
	if err := next.validateBookmarks(); err != nil {
		return err
	}
	// Re-read the file, never the effective config. Keep even unknown fields
	// and leave absent credentials absent.
	fields := make(map[string]json.RawMessage)
	if err := readConfig(e.path, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("invalid config.json")
	}
	data, err := json.Marshal(next.Bookmarks)
	if err != nil {
		return err
	}
	fields["bookmarks"] = data
	if err := saveConfig(e.path, fields); err != nil {
		return err
	}
	e.bookmarks = next.Bookmarks
	return nil
}

// Add the current page, or drop it when that exact URL is already saved.
func (e *bookmarkEditor) toggle(page, title string) error {
	if strings.ContainsAny(page, "\r\n\x00") {
		return errors.New("bookmarks need an http(s) URL with a host and a valid name")
	}
	page = strings.TrimSpace(page)
	next := slices.Clone(e.bookmarks)
	if i := slices.IndexFunc(next, func(b bookmark) bool { return b.URL == page }); i >= 0 {
		return e.save(slices.Delete(next, i, i+1))
	}
	return e.save(append(next, bookmark{Name: title, URL: page}))
}

func (e *bookmarkEditor) remove(index int) error {
	if index < 0 || index >= len(e.bookmarks) {
		return errors.New("invalid bookmark index")
	}
	return e.save(slices.Delete(slices.Clone(e.bookmarks), index, index+1))
}

func start() error {
	// Do not put secret defaults in flag.Usage or pass the environment token
	// down to WebKit helpers or VTE children. The chat uses its own normal login cookie.
	var server, token, startURL string
	flag.StringVar(&server, "url", "", "Diablet server origin")
	flag.StringVar(&token, "token", "", "Diablet token (prefer config.json)")
	flag.StringVar(&startURL, "start-url", "", "initial browser page")
	flag.Parse()
	if server == "" {
		server = os.Getenv("DIABLET_URL")
	}
	if token == "" {
		token = os.Getenv("DIABLET_AUTH_TOKEN")
	}
	if err := os.Unsetenv("DIABLET_AUTH_TOKEN"); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path := filepath.Join(home, ".config", "diablet-desktop", "config.json")
	cfg, err := loadConfig(path)
	if err != nil {
		return err
	}
	if server != "" {
		// Never send the saved key to a different server via a URL override.
		if strings.TrimRight(server, "/") != strings.TrimRight(cfg.ServerURL, "/") {
			cfg.Token = ""
		}
		cfg.ServerURL = server
	}
	if token != "" {
		cfg.Token = token
	}
	if startURL != "" {
		cfg.StartURL = startURL
	}
	win, err := newWindow()
	if err != nil {
		return err
	}
	prompt := cfg.ServerURL == "" || cfg.Token == ""
	if prompt && !win.configure(&cfg) {
		return nil
	}
	if err := cfg.validate(); err != nil {
		return err
	}
	if prompt {
		if err := saveConfig(path, cfg); err != nil {
			return err
		}
	}
	toggle := sharingToggle(cfg, win)
	win.run(cfg, path, toggle)
	toggle(false, false, false)
	return nil
}

func main() {
	if err := start(); err != nil {
		fmt.Fprintln(os.Stderr, "diablet-desktop:", err)
		os.Exit(1)
	}
}
