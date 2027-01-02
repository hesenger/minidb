package server

import (
	"io"
	"os/exec"
	"sync"
	"syscall"
)

// family is a group of processes that ends with this one, however it ends: with a test that takes too
// long or a kill there is no cleanup, and the servers would stay. The shell reads from a pipe that only
// this process holds, and when it is closed kills its whole group.
var family = sync.OnceValues(func() (*syscall.SysProcAttr, error) {
	cmd := exec.Command("/bin/sh", "-c", "read end; kill -KILL 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	end, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Without this the pipe would be closed when nothing refers to it.
	familyEnd = end
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &syscall.SysProcAttr{Setpgid: true, Pgid: cmd.Process.Pid}, nil
})

var familyEnd io.Closer
