package desktop

import (
	"strings"
	"testing"
	"time"
)

func TestValidate(t *testing.T) {
	for _, r := range []Request{
		{Want: "text"}, {Want: "terminal"}, {Want: "screenshot"}, {Want: "back"}, {Want: "reload"},
		{Want: "snapshot", Interactive: true, Selector: strings.Repeat("é", 256)},
		{Want: "click", Ref: "e1"}, {Want: "fill", Ref: "e99999", Value: strings.Repeat("x", 65536)},
		{Want: "check", Ref: "e10"}, {Want: "uncheck", Ref: "e21"}, {Want: "select", Ref: "e9", Value: "ñ"},
		{Want: "wait"}, {Want: "wait", Selector: "#root", Value: "ready", TimeoutMS: 100}, {Want: "wait", TimeoutMS: 15000},
		{Want: "goto", URL: "http://localhost:9000"}, {Want: "goto", URL: "https://x/" + strings.Repeat("x", 4086)},
	} {
		if err := Validate(r); err != nil {
			t.Errorf("%s: %v", r.Want, err)
		}
	}
	for _, key := range strings.Fields("Enter Space Tab Escape Backspace ArrowDown ArrowUp ArrowLeft ArrowRight") {
		if err := Validate(Request{Want: "press", Key: key}); err != nil {
			t.Errorf("%s: %v", key, err)
		}
	}
	for _, direction := range []string{"up", "down", "top", "bottom"} {
		if err := Validate(Request{Want: "scroll", Direction: direction, Amount: 20000}); err != nil {
			t.Error(err)
		}
	}
	invalid := []Request{
		{}, {Want: "eval"}, {Want: "click"}, {Want: "text", Value: "x"}, {Want: "snapshot", Ref: "e1"},
		{Want: "snapshot", Selector: strings.Repeat("é", 257)}, {Want: "fill", Ref: "e1", Value: strings.Repeat("x", 65537)},
		{Want: "wait", TimeoutMS: -1}, {Want: "wait", TimeoutMS: 99}, {Want: "wait", TimeoutMS: 15001},
		{Want: "press", Key: "enter"}, {Want: "press", Key: "Ctrl+C"}, {Want: "press"},
		{Want: "scroll", Direction: "left"}, {Want: "scroll", Direction: "up", Amount: -1}, {Want: "scroll", Direction: "down", Amount: 20001},
	}
	for _, ref := range []string{"e0", "e01", "e100000", "@e1", "e9\n", "e-1", "E1", "1", " e1"} {
		invalid = append(invalid, Request{Want: "click", Ref: ref})
	}
	for _, url := range []string{"", "//x", "https://", "https://:80", "https:///x", "file:///x", "javascript:void(0)", "about:blank", "data:text/plain,x", "ftp://x", "https://x/\x00", "https://x/\n", "http://x/\u0081", "https://x/" + strings.Repeat("x", 4087)} {
		invalid = append(invalid, Request{Want: "goto", URL: url})
	}
	for i, r := range invalid {
		if Validate(r) == nil {
			t.Errorf("accepted invalid %s at %d", r.Want, i)
		}
	}
}

func TestTimeout(t *testing.T) {
	for r, want := range map[Request]time.Duration{
		{Want: "snapshot"}: 10 * time.Second, {Want: "click"}: 10 * time.Second, {Want: "wait"}: 8 * time.Second,
		{Want: "wait", TimeoutMS: 15000}: 18 * time.Second, {Want: "wait", TimeoutMS: 100}: 3100 * time.Millisecond,
	} {
		if got := r.Timeout(); got != want {
			t.Errorf("%+v: %v != %v", r, got, want)
		}
	}
}
