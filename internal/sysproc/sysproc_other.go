//go:build !windows

package sysproc

import "os/exec"

// Hide is a no-op outside Windows.
func Hide(cmd *exec.Cmd) {}

// Start runs cmd.
func Start(cmd *exec.Cmd) error { return cmd.Start() }
