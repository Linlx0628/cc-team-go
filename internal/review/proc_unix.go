//go:build unix

package review

import (
	"os"
	"os/exec"
	"syscall"
)

// setSysProcAttr puts the child in its own process group so a timeout or a
// cancel can terminate the whole tree (ocr may spawn git/pnpm children).
func setSysProcAttr(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// killProcessGroup signals the child's process group; falls back to the child.
func killProcessGroup(p *os.Process, sig syscall.Signal) {
	if p == nil {
		return
	}
	if err := syscall.Kill(-p.Pid, sig); err != nil {
		_ = p.Signal(sig)
	}
}
