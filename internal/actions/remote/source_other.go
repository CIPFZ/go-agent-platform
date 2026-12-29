//go:build !windows

package remote

import (
	"errors"
	"os"
	"os/exec"
)

// The remote desktop is implemented for Windows only.
func platformCandidates() []candidate { return nil }

func platformDisplayActive() bool { return true }

func hideWindow(*exec.Cmd) {}

func newDuplicationGrabber(Params) (grabber, error) {
	return nil, errors.New("desktop duplication is a Windows feature")
}

func framePipe(int) (r, w *os.File, err error) { return os.Pipe() }

func keepDisplayOn() func() { return func() {} }
