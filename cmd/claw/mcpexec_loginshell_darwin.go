//go:build darwin

package main

// mcpexec_loginshell_darwin.go - the login shell from DirectoryService, the
// record SHELL is set from at login.

import (
	"context"
	"os/exec"
	"strings"
)

// loginShellFromDirectory asks DirectoryService for the current user's shell:
// `dscl . -read ~ UserShell` answers with "UserShell: /bin/zsh".
func loginShellFromDirectory() string {
	ctx, cancel := context.WithTimeout(context.Background(), directoryLoginShellTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "dscl", ".", "-read", "~", "UserShell").Output()
	if err != nil {
		return ""
	}
	_, path, ok := strings.Cut(strings.TrimSpace(string(out)), "UserShell:")
	if !ok {
		return ""
	}
	path = strings.TrimSpace(path)
	if !usableLoginShell(path) {
		return ""
	}
	return path
}
