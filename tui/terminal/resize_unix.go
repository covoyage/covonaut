//go:build !windows

package terminal

import (
	"os"
	"os/signal"
	"syscall"
)

func startResizeNotifications(events chan os.Signal) func() {
	signal.Notify(events, syscall.SIGWINCH)
	return func() { signal.Stop(events) }
}

func startTerminationNotifications(events chan os.Signal) func() {
	signal.Notify(events, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	return func() { signal.Stop(events) }
}

func reraiseTerminationSignal(sig os.Signal) {
	if s, ok := sig.(syscall.Signal); ok {
		_ = syscall.Kill(syscall.Getpid(), s)
		return
	}
	os.Exit(1)
}
