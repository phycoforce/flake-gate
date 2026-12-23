package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// stopped is the signal that ended a run early.
type stopped struct{ syscall.Signal }

func (s stopped) Error() string { return "stopped by a signal: " + s.String() }

// giveUp is how long a stopped run may take to clean up. It never ends if
// nobody reads what it is writing.
var giveUp = 30 * time.Second

// untilStopped returns a context that ends at a signal that would have ended
// the program, so that its temporary files can still be deleted.
func untilStopped() (context.Context, func()) {
	asked, pipes := make(chan os.Signal, 1), make(chan os.Signal, 1)
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(s) { // nohup, or a script's background job
			signal.Notify(asked, s)
		}
	}
	signal.Notify(pipes, syscall.SIGPIPE)
	ctx, cancel := context.WithCancelCause(context.Background())
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case s := <-asked:
				why := stopped{s.(syscall.Signal)}
				cancel(why)
				time.AfterFunc(giveUp, func() { os.Exit(why.die()) })
				fmt.Fprintln(os.Stderr, "flake-gate: interrupted, cleaning up") // takes seconds after --cold
			case <-pipes: // also sent when a cache resets a connection
				if abandoned(1) || abandoned(2) {
					cancel(stopped{syscall.SIGPIPE})
				}
			}
		}
	}()
	return ctx, func() {
		cancel(nil)
		signal.Stop(asked)
		signal.Stop(pipes)
	}
}

// abandoned reports whether the other end of a pipe is gone.
func abandoned(fd int) bool {
	poll, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		return false
	}
	defer syscall.Close(poll)
	if err := syscall.EpollCtl(poll, syscall.EPOLL_CTL_ADD, fd, &syscall.EpollEvent{}); err != nil {
		return false // a file
	}
	n, _ := syscall.EpollWait(poll, make([]syscall.EpollEvent, 1), 0)
	return n > 0 // errors are reported without asking for them
}

// die ends the program the way the signal would have, which no exit code can
// be mistaken for and which also stops a script.
func (s stopped) die() int {
	if s.Signal != syscall.SIGPIPE { // Go does not die of a sent one
		signal.Reset(s.Signal)
		_ = syscall.Kill(os.Getpid(), s.Signal)
		time.Sleep(time.Second) // another thread may get it
	}
	return 128 + int(s.Signal)
}
