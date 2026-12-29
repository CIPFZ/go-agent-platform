//go:build windows

package win

import (
	"runtime"
	"sync"
)

var procSetThreadExecutionState = kernel32.NewProc("SetThreadExecutionState")

// KeepDisplayOn turns the display on without any input and keeps it, and the
// computer, from going to sleep until release is called.
func KeepDisplayOn() (release func()) {
	const systemRequired, displayRequired, continuous = 0x1, 0x2, 0x80000000
	stop, set := make(chan struct{}), make(chan struct{})
	// The state belongs to the thread that sets it.
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		_, _ = Call(procSetThreadExecutionState, systemRequired|displayRequired)
		_, _ = Call(procSetThreadExecutionState, continuous|systemRequired|displayRequired)
		close(set)
		<-stop
		_, _ = Call(procSetThreadExecutionState, continuous)
	}()
	<-set
	return sync.OnceFunc(func() { close(stop) })
}
