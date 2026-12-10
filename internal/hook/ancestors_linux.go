//go:build linux

package hook

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"

	"github.com/avislash/crucible/internal/ancestry"
)

// Ancestors returns the hook's ancestor processes, nearest first, by reading
// /proc/<pid>/stat. It stops at PID 1, after maxAncestorLevels levels, or on
// the first error.
func Ancestors() []ancestry.Ancestor {
	var ancestors []ancestry.Ancestor
	pid := os.Getppid()
	for level := 0; level < maxAncestorLevels && pid > 1; level++ {
		ppid, command, err := procStat(pid)
		if err != nil {
			break
		}
		ancestors = append(ancestors, ancestry.Ancestor{PID: pid, Command: command})
		if ppid <= 1 {
			break
		}
		pid = ppid
	}
	return ancestors
}

// procStat parses /proc/<pid>/stat, returning the parent PID and the command
// name. The command name is the text between the first '(' and the last ')'.
func procStat(pid int) (int, string, error) {
	path := "/proc/" + strconv.Itoa(pid) + "/stat"
	data, err := os.ReadFile(path) // #nosec G304 -- pid is an integer, never user input
	if err != nil {
		return 0, "", err
	}

	open := bytes.IndexByte(data, '(')
	closeIndex := bytes.LastIndexByte(data, ')')
	if open < 0 || closeIndex <= open {
		return 0, "", errors.New("hook: malformed /proc stat")
	}
	command := string(data[open+1 : closeIndex])

	// After the command come the state and parent PID fields.
	fields := strings.Fields(string(data[closeIndex+1:]))
	if len(fields) < 2 {
		return 0, "", errors.New("hook: malformed /proc stat")
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, "", err
	}
	return ppid, command, nil
}
