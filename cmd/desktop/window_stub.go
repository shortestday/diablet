//go:build !linux || !cgo

package main

import "errors"

func newWindow() (window, error) {
	return nil, errors.New("desktop requires Linux with CGO, GTK3 and WebKitGTK 4.1")
}
