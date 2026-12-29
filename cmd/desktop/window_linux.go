//go:build linux && cgo

package main

/*
#cgo pkg-config: gtk+-3.0 webkit2gtk-4.1 vte-2.91
#include <stdint.h>
#include <stdlib.h>
#include <glib.h>
int desktop_init(void);
int desktop_configure(char **url, char **token);
void desktop_preset(char **preset);
void desktop_clear_presets(void);
void desktop_bookmark(char **bm);
void desktop_clear_bookmarks(void);
void desktop_show_bookmarks(int changed);
void desktop_run(char *url, char *start, uintptr_t toggle, uintptr_t editor, uintptr_t bookmarks);
void desktop_queue(uintptr_t job);
int desktop_read(uintptr_t job, int screenshot);
int desktop_terminal(char **title, char **text);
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

// GTK copies the name and literal argv before returning. No preset or
// command arguments are accepted from the bridge.
func addPreset(p terminalPreset) {
	args := make([]*C.char, 0, len(p.Cmd)+3)
	for _, value := range append([]string{p.Name, formatCommand(p.Cmd)}, p.Cmd...) {
		str := C.CString(value)
		defer C.free(unsafe.Pointer(str))
		args = append(args, str)
	}
	args = append(args, nil)
	C.desktop_preset(&args[0])
}

// Each vector is [name, url, NULL]; GTK copies both strings before returning.
func addBookmark(b bookmark) {
	str := C.CString(b.Name)
	defer C.free(unsafe.Pointer(str))
	link := C.CString(b.URL)
	defer C.free(unsafe.Pointer(link))
	C.desktop_bookmark(&[2]*C.char{str, link}[0])
}

// GTK calls these on the UI thread after the user clicked the star or ×.
// Only the bookmark editor handle and plain strings cross into Go; nothing
// here is reachable from the SSE bridge.
func showBookmarks(editor *bookmarkEditor, changed bool) {
	C.desktop_clear_bookmarks()
	for _, b := range editor.bookmarks {
		addBookmark(b)
	}
	if changed {
		C.desktop_show_bookmarks(1)
	} else {
		C.desktop_show_bookmarks(0)
	}
}

//export toggleBookmark
func toggleBookmark(id C.uintptr_t, page, title *C.char) {
	e := cgo.Handle(id).Value().(*bookmarkEditor)
	if err := e.toggle(C.GoString(page), C.GoString(title)); err != nil {
		showBookmarks(e, false)
		return
	}
	showBookmarks(e, true)
}

//export removeBookmark
func removeBookmark(id C.uintptr_t, index C.uint) {
	e := cgo.Handle(id).Value().(*bookmarkEditor)
	if err := e.remove(int(index)); err != nil {
		showBookmarks(e, false)
		return
	}
	showBookmarks(e, true)
}

//export savePresets
func savePresets(id C.uintptr_t, remove C.int, name, command *C.char) *C.char {
	e := cgo.Handle(id).Value().(*presetEditor)
	if err := e.save(int(remove), C.GoString(name), C.GoString(command)); err != nil {
		return C.CString(err.Error()) // freed by the dialog
	}
	C.desktop_clear_presets()
	for _, p := range e.presets {
		addPreset(p)
	}
	return nil
}

func (gtkWindow) run(cfg config, path string, toggle func(bool, bool)) {
	editor := cgo.NewHandle(&presetEditor{path: path, presets: cfg.Terminals})
	defer editor.Delete()
	for _, p := range cfg.Terminals {
		addPreset(p)
	}
	bookmarks := cgo.NewHandle(&bookmarkEditor{path: path, bookmarks: cfg.Bookmarks})
	defer bookmarks.Delete()
	url, start := C.CString(cfg.ServerURL), C.CString(cfg.StartURL)
	defer C.free(unsafe.Pointer(url))
	defer C.free(unsafe.Pointer(start))
	h := cgo.NewHandle(toggle)
	defer h.Delete()
	C.desktop_run(url, start, C.uintptr_t(h), C.uintptr_t(editor), C.uintptr_t(bookmarks))
}

//export desktopToggle
func desktopToggle(id C.uintptr_t, tab, term C.int) {
	cgo.Handle(id).Value().(func(bool, bool))(tab != 0, term != 0)
}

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
	case j.want == "terminal":
		h.Delete()
		var title, text *C.char
		if C.desktop_terminal(&title, &text) == 0 {
			j.result <- desktop.Reply{Error: desktop.TerminalOff}
		} else if title == nil {
			j.result <- desktop.Reply{Error: desktop.NoTerminal}
		} else {
			defer C.g_free(C.gpointer(text))
			j.result <- desktop.Reply{Title: C.GoString(title), Text: C.GoString(text)}
		}
	case j.want == "text" || j.want == "screenshot":
		var screenshot C.int
		if j.want == "screenshot" {
			screenshot = 1
		}
		if C.desktop_read(id, screenshot) == 0 {
			h.Delete()
			j.result <- desktop.Reply{Error: desktop.TabOff}
		}
	default:
		h.Delete()
		j.result <- desktop.Reply{Error: "invalid desktop read"}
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
