//go:build linux && cgo

package main

/*
#cgo pkg-config: gtk+-3.0 webkit2gtk-4.1 vte-2.91
#include <stdint.h>
#include <stdlib.h>
#include <gio/gio.h>
int desktop_init(void);
int desktop_configure(char **url, char **token);
void desktop_preset(char **preset);
void desktop_clear_presets(void);
void desktop_bookmark(char **bm);
void desktop_clear_bookmarks(void);
void desktop_show_bookmarks(void);
void desktop_run(char *url, char *start, uintptr_t toggle, uintptr_t editor, uintptr_t bookmarks,
                 const void *icon, size_t icon_len);
void desktop_queue(uintptr_t job);
int desktop_read(uintptr_t job, GCancellable *cancel, const char *want, const char *url,
                 const char *dom_engine_js, const char *json);
int desktop_terminal(char **title, char **text);
void desktop_off(void);
void *desktop_png(void *surface, int *length);
*/
import "C"

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"runtime"
	"runtime/cgo"
	"unsafe"

	"diablet/internal/desktop"
)

//go:embed dom_engine.js
var domEngine string

//go:embed icon.png
var appIconPNG []byte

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
	C.desktop_bookmark(&[3]*C.char{str, link, nil}[0])
}

// GTK calls these on the UI thread after the user clicked the star or ×.
// Only the bookmark editor handle and plain strings cross into Go; nothing
// here is reachable from the SSE bridge.
func showBookmarks(editor *bookmarkEditor) {
	C.desktop_clear_bookmarks()
	for _, b := range editor.bookmarks {
		addBookmark(b)
	}
	C.desktop_show_bookmarks()
}

//export toggleBookmark
func toggleBookmark(id C.uintptr_t, page, title *C.char) {
	e := cgo.Handle(id).Value().(*bookmarkEditor)
	_ = e.toggle(C.GoString(page), C.GoString(title))
	showBookmarks(e)
}

//export removeBookmark
func removeBookmark(id C.uintptr_t, index C.uint) {
	e := cgo.Handle(id).Value().(*bookmarkEditor)
	_ = e.remove(int(index))
	showBookmarks(e)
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

func (gtkWindow) run(cfg config, path string, toggle func(bool, bool, bool)) {
	editor := cgo.NewHandle(&presetEditor{path: path, presets: cfg.Terminals})
	defer editor.Delete()
	for _, p := range cfg.Terminals {
		addPreset(p)
	}
	bookmarks := cgo.NewHandle(&bookmarkEditor{path: path, bookmarks: cfg.Bookmarks})
	defer bookmarks.Delete()
	for _, b := range cfg.Bookmarks {
		addBookmark(b)
	}
	url, start := C.CString(cfg.ServerURL), C.CString(cfg.StartURL)
	defer C.free(unsafe.Pointer(url))
	defer C.free(unsafe.Pointer(start))
	h := cgo.NewHandle(toggle)
	defer h.Delete()
	C.desktop_run(url, start, C.uintptr_t(h), C.uintptr_t(editor), C.uintptr_t(bookmarks),
		unsafe.Pointer(unsafe.SliceData(appIconPNG)), C.size_t(len(appIconPNG)))
}

//export desktopToggle
func desktopToggle(id C.uintptr_t, tab, control, term C.int) {
	cgo.Handle(id).Value().(func(bool, bool, bool))(tab != 0, control != 0, term != 0)
}

// Only integer handles cross the asynchronous boundary. The last callback
// owns the handle even if the network goroutine has already timed out.
type job struct {
	ctx    context.Context
	req    desktop.Request
	cancel *C.GCancellable
	result chan desktop.Reply
}

func (gtkWindow) stopSharing(ctx context.Context) {
	C.desktop_queue(C.uintptr_t(cgo.NewHandle(job{ctx: ctx})))
}

func (gtkWindow) read(ctx context.Context, req desktop.Request) desktop.Reply {
	// Separate references for the worker and GTK idle source: cancellation
	// can race with dispatch. WebKit retains its own ref for async work.
	cancel := C.g_cancellable_new()
	defer C.g_object_unref(C.gpointer(cancel))
	C.g_object_ref(C.gpointer(cancel))
	j := job{ctx, req, cancel, make(chan desktop.Reply, 1)}
	C.desktop_queue(C.uintptr_t(cgo.NewHandle(j)))
	select {
	case reply := <-j.result:
		return reply
	case <-ctx.Done():
		C.g_cancellable_cancel(cancel)
		return desktop.Reply{Error: "cancelled"}
	}
}

//export desktopIdle
func desktopIdle(id C.uintptr_t) {
	h := cgo.Handle(id)
	j := h.Value().(job)
	if j.cancel != nil {
		defer C.g_object_unref(C.gpointer(j.cancel))
	}
	switch {
	case j.ctx.Err() != nil:
		h.Delete()
	case j.result == nil:
		h.Delete()
		C.desktop_off()
	case j.req.Want == "terminal":
		h.Delete()
		var title, text *C.char
		if C.desktop_terminal(&title, &text) == 0 {
			j.result <- refused("terminal")
		} else if title == nil {
			j.result <- desktop.Reply{Error: desktop.NoTerminal, ErrorCode: "no_terminal"}
		} else {
			defer C.g_free(C.gpointer(text))
			j.result <- desktop.Reply{Title: C.GoString(title), Text: C.GoString(text)}
		}
	default:
		payload, _ := json.Marshal(j.req)
		want, url := C.CString(j.req.Want), C.CString(j.req.URL)
		engine, params := C.CString(domEngine), C.CString(string(payload))
		defer C.free(unsafe.Pointer(want))
		defer C.free(unsafe.Pointer(url))
		defer C.free(unsafe.Pointer(engine))
		defer C.free(unsafe.Pointer(params))
		if C.desktop_read(id, j.cancel, want, url, engine, params) == 0 {
			h.Delete()
			j.result <- refused(j.req.Want)
		}
	}
}

//export desktopLocation
func desktopLocation(id C.uintptr_t, url, title *C.char) {
	h := cgo.Handle(id)
	j := h.Value().(job)
	h.Delete()
	if j.ctx.Err() == nil {
		j.result <- desktop.Reply{URL: C.GoString(url), Title: C.GoString(title)}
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
