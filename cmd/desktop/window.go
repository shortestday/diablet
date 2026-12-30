package main

import (
	"context"

	"diablet/internal/desktop"
)

// configure and run belong to the UI thread. read and stopSharing marshal
// work back to it; a cancelled context must not affect a subsequent session.
type window interface {
	configure(*config) bool
	run(cfg config, path string, toggle func(tab, control, term bool))
	read(context.Context, desktop.Request) desktop.Reply
	stopSharing(context.Context)
}
