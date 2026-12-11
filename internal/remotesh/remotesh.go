// Package remotesh builds command lines that run shell scripts on a remote
// over ssh.
package remotesh

import "strings"

// Command is a command line that runs script under sh with args. name is
// the script's $0, which shows up in the remote's process list and in sh's
// error messages.
func Command(name, script string, args ...string) string {
	cmd := "sh -c " + Quote(script) + " " + Quote(name)
	for _, a := range args {
		cmd += " " + Quote(a)
	}
	return cmd
}

// Quote quotes s as one word for a POSIX shell.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
