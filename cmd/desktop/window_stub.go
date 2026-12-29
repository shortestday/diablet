//go:build !linux || !cgo

package main

import "errors"

func newWindow() (window, error) {
	return nil, errors.New("desktop requires Linux with CGO, GTK3, WebKitGTK 4.1 and VTE 2.91")
}
