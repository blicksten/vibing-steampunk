//go:build !windows

package lint

import "os/exec"

// hideWindow does nothing: only Windows opens console windows for a child.
func hideWindow(*exec.Cmd) {}
