//go:build !(aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris)

package main

import "context"

func mainSignalContext() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}
