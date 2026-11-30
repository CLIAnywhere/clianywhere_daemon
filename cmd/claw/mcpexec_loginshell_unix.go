//go:build !windows

package main

// mcpexec_loginshell_unix.go - which shell is the user's login shell
// (PLAN_MCP.md 5.3). Windows has no equivalent: platformLoginShell is empty
// there and the default stays cmd.exe.

import (
	"os"
	"strings"
	"time"
)

// directoryLoginShellTimeout bounds the lookup in the system directory.
const directoryLoginShellTimeout = 3 * time.Second

// platformLoginShell returns the path of the user's login shell, or "" when it
// is unknown or unusable.
//
// SHELL is what every login session exports and what the daemon normally
// inherits. Only when it is missing (cron, a bare service manager) or names
// something unusable is the system directory asked.
func platformLoginShell() string {
	if path := strings.TrimSpace(os.Getenv("SHELL")); usableLoginShell(path) {
		return path
	}
	return loginShellFromDirectory()
}
