//go:build !windows

package media

import "os/exec"

func hideSubprocessWindow(_ *exec.Cmd) {}
