//go:build !windows

package tool

import (
	"os/exec"
	"syscall"
)

// setCredential runs cmd as c with exactly c's supplementary groups (an empty
// list when it names none: the child must not keep the parent's groups).
func setCredential(cmd *exec.Cmd, c Credential) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	groups := append([]uint32{}, c.Groups...)
	cmd.SysProcAttr.Credential = &syscall.Credential{Uid: c.UID, Gid: c.GID, Groups: groups}
	return nil
}
