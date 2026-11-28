package shell

import (
	"os"
	"strconv"
	"syscall"
)

// killSession sends SIGKILL to every process left in session sid (bash's
// background jobs live in their own process groups but in bash's session).
func killSession(sid int) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == sid {
			continue
		}
		data, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue // exited meanwhile
		}
		if s, ok := statSession(data); ok && s == sid {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}
