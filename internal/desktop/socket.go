package desktop

import (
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
	client := http.Client{Timeout: 12 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}
	defer client.CloseIdleConnections()
	res, err := client.Get("http://unix/desktop-tab?want=" + want)
	if err != nil {
		return Reply{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		return Reply{}, fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(msg)))
	}
	var reply Reply
	if err := json.NewDecoder(io.LimitReader(res.Body, MaxBody)).Decode(&reply); err != nil {
		return Reply{}, err
	}
	return reply, nil
}
