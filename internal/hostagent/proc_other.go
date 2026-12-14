//go:build windows

package hostagent

import "os/exec"

func setProcessGroup(_ *exec.Cmd) {}

func signalProcessGroupTerm(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func signalProcessGroupKill(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
