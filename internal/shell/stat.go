package shell

import (
	"bytes"
	"strconv"
)

// statSession returns the session ID from the contents of /proc/<pid>/stat:
// "pid (comm) state ppid pgrp session ...". comm may contain spaces and
// parentheses, so fields are counted from the last ')'.
func statSession(stat []byte) (int, bool) {
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, false
	}
	f := bytes.Fields(stat[i+1:])
	if len(f) < 4 {
		return 0, false
	}
	sid, err := strconv.Atoi(string(f[3]))
	if err != nil {
		return 0, false
	}
	return sid, true
}
