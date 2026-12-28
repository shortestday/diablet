//go:build linux && cgo

package main

/*
#cgo pkg-config: gtk+-3.0 webkit2gtk-4.1
#include <stdint.h>
#include <stdlib.h>
#include <glib.h>
int desktop_init(void);
int desktop_configure(char **url, char **token);
void desktop_run(char *url, char *start, uintptr_t toggle);
void desktop_queue(uintptr_t job);
void desktop_read(uintptr_t job, int screenshot);
void desktop_off(void);
void *desktop_png(void *surface, int *length);
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"runtime/cgo"
	"unsafe"

	"diablet/internal/desktop"
)

// Keep main on the process startup thread, including the first GTK call.
func init() { runtime.LockOSThread() }

type gtkWindow struct{}

func newWindow() (window, error) {
	if C.desktop_init() == 0 {
		return nil, errors.New("could not open GTK display")
	}
	return gtkWindow{}, nil
}

func (gtkWindow) configure(cfg *config) bool {
	server, token := C.CString(cfg.ServerURL), C.CString(cfg.Token)
	defer C.free(unsafe.Pointer(server))
	defer C.free(unsafe.Pointer(token))
	if C.desktop_configure(&server, &token) == 0 {
		return false
	}
	defer C.g_free(C.gpointer(server))
	defer C.g_free(C.gpointer(token))
	cfg.ServerURL, cfg.Token = C.GoString(server), C.GoString(token)
	return true
}

func (gtkWindow) run(cfg config, toggle func(bool)) {
	url, start := C.CString(cfg.ServerURL), C.CString(cfg.StartURL)
	defer C.free(unsafe.Pointer(url))
	defer C.free(unsafe.Pointer(start))
	h := cgo.NewHandle(toggle)
	defer h.Delete()
	C.desktop_run(url, start, C.uintptr_t(h))
}

//export desktopToggle
func desktopToggle(id C.uintptr_t, on C.int) { cgo.Handle(id).Value().(func(bool))(on != 0) }

// Only integer handles cross the asynchronous boundary. The last callback
// owns the handle even if the network goroutine has already timed out.
type job struct {
	ctx    context.Context
	want   string
	result chan desktop.Reply
}

func (gtkWindow) stopSharing(ctx context.Context) {
	C.desktop_queue(C.uintptr_t(cgo.NewHandle(job{ctx: ctx})))
}

func (gtkWindow) read(ctx context.Context, want string) desktop.Reply {
	j := job{ctx, want, make(chan desktop.Reply, 1)}
	C.desktop_queue(C.uintptr_t(cgo.NewHandle(j)))
	select {
	case reply := <-j.result:
		return reply
	case <-ctx.Done():
		return desktop.Reply{Error: "cancelled"}
	}
}

//export desktopIdle
func desktopIdle(id C.uintptr_t) {
	h := cgo.Handle(id)
	j := h.Value().(job)
	switch {
	case j.ctx.Err() != nil:
		h.Delete()
	case j.result == nil:
		h.Delete()
		C.desktop_off()
	case j.want == "screenshot":
		C.desktop_read(id, 1)
	default:
		C.desktop_read(id, 0)
	}
}

//export desktopText
func desktopText(id C.uintptr_t, text *C.char) {
	h := cgo.Handle(id)
	j := h.Value().(job)
	h.Delete()
	if j.ctx.Err() != nil {
		return
	}
	raw := C.GoString(text)
	go func() {
		var reply desktop.Reply
		if json.Unmarshal([]byte(raw), &reply) != nil {
			reply = desktop.Reply{Error: "unable to read tab"}
		}
		j.result <- reply
	}()
}

//export desktopImage
func desktopImage(id C.uintptr_t, url, title *C.char, surface unsafe.Pointer) {
	h := cgo.Handle(id)
	j := h.Value().(job)
	h.Delete()
	reply := desktop.Reply{URL: C.GoString(url), Title: C.GoString(title)}
	// The snapshot callback transfers sole ownership of a Cairo image surface,
	// not a GTK widget. Compress it off the GTK loop, then release the buffer.
	go func() {
		var n C.int
		png := C.desktop_png(surface, &n)
		defer C.g_free(C.gpointer(png))
		if j.ctx.Err() != nil {
			return
		}
		if png == nil {
			reply.Error = "unable to capture tab"
		} else {
			reply.Screenshot = C.GoBytes(png, n)
		}
		j.result <- reply
	}()
}
