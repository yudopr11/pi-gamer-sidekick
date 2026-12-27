//go:build !windows

package rpc

import "os/exec"

func configureHiddenProcess(_ *exec.Cmd) {}
