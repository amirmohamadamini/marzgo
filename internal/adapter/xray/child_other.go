//go:build !linux

package xray

import "os/exec"

func (l *processLogs) startManaged(cmd *exec.Cmd) (<-chan struct{}, error) { return l.start(cmd) }
