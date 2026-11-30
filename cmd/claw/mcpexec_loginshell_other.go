//go:build !windows && !darwin

package main

// mcpexec_loginshell_other.go - the login shell from the password directory on
// Linux and the other Unix-like systems.

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// loginShellFromDirectory reads the shell field of the current user's entry:
// getent first, which goes through the name service switch (sssd, LDAP, ...),
// and /etc/passwd when that is not available or has no answer.
func loginShellFromDirectory() string {
	uid := strconv.Itoa(os.Getuid())

	ctx, cancel := context.WithTimeout(context.Background(), directoryLoginShellTimeout)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "getent", "passwd", uid).Output(); err == nil {
		if path := passwdShell(string(out)); usableLoginShell(path) {
			return path
		}
	}

	if out, err := os.ReadFile("/etc/passwd"); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.SplitN(line, ":", 7)
			if len(fields) == 7 && fields[2] == uid {
				if path := fields[6]; usableLoginShell(path) {
					return path
				}
				return ""
			}
		}
	}
	return ""
}

// passwdShell returns the shell field of one passwd line, "" for anything
// that is not one.
func passwdShell(line string) string {
	fields := strings.SplitN(strings.TrimSpace(line), ":", 7)
	if len(fields) != 7 {
		return ""
	}
	return fields[6]
}
