//go:build windows

package review

import (
	"os"
	"os/exec"
	"syscall"
)

func setSysProcAttr(cmd *exec.Cmd) {}

func killProcessGroup(p *os.Process, sig syscall.Signal) {
	if p != nil {
		_ = p.Kill()
	}
}
