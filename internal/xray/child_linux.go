package xray

import (
	"os/exec"
	"runtime"
	"syscall"
)

func (l *processLogs) startManaged(cmd *exec.Cmd) (<-chan struct{}, error) {
	// Linux ties Pdeathsig to the creating thread. Keep it alive until this
	// child exits, even when the goroutine handling the panel RPC returns.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	started := make(chan struct{})
	var done <-chan struct{}
	var err error
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		done, err = l.start(cmd)
		close(started)
		if err == nil {
			<-done
		}
	}()
	<-started
	return done, err
}
