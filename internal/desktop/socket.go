package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

func SocketPath() string {
	sock := strings.TrimSpace(os.Getenv("SCOUT_SOCK"))
	if sock == "" {
		sock = "/tmp/diablet-scout.sock"
	}
	return sock
}

func Fetch(sock, want string) (Reply, error) {
	if !ValidWant(want) {
		return Reply{}, fmt.Errorf("invalid desktop read")
	}
	return exchange(sock, Request{Want: want}, true)
}

func Act(sock string, r Request) (Reply, error) {
	if err := Validate(r); err != nil {
		return Reply{}, err
	}
	return exchange(sock, r, false)
}

func exchange(sock string, r Request, legacy bool) (Reply, error) {
	client := http.Client{Timeout: r.Timeout() + 2*time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}
	defer client.CloseIdleConnections()
	var res *http.Response
	var err error
	if legacy {
		res, err = client.Get("http://unix/desktop-tab?want=" + r.Want)
	} else {
		body, _ := json.Marshal(r)
		res, err = client.Post("http://unix/desktop-tab/act", "application/json", bytes.NewReader(body))
	}
	if err != nil {
		return Reply{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		var failure Reply
		if !legacy && json.Unmarshal(msg, &failure) == nil && failure.Error != "" {
			return failure, fmt.Errorf("%s: %s", res.Status, failure.Error)
		}
		return Reply{}, fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(msg)))
	}
	var reply Reply
	if err := json.NewDecoder(io.LimitReader(res.Body, MaxBody)).Decode(&reply); err != nil {
		return Reply{}, err
	}
	return reply, nil
}
