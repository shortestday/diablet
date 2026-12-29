package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type terminalPreset struct {
	Name string   `json:"name"`
	Cmd  []string `json:"cmd"`
}

type config struct {
	ServerURL string           `json:"server_url"`
	Token     string           `json:"token"`
	StartURL  string           `json:"start_url,omitempty"`
	Terminals []terminalPreset `json:"terminals,omitempty"`
}

func loadConfig(path string) (config, error) {
	var cfg config
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return cfg, errors.New("config.json must be a regular file with permissions 0600")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return cfg, errors.New("invalid config.json")
	}
	return cfg, nil
}

func saveConfig(path string, cfg config) error {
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
	win.run(cfg, toggle)
	toggle(false, false)
	return nil
}

func main() {
	if err := start(); err != nil {
		fmt.Fprintln(os.Stderr, "diablet-desktop:", err)
		os.Exit(1)
	}
}
