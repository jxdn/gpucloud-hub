//go:build windows

package shell

import (
	"errors"
	"log/slog"
	"os"
	"time"
)

// The web shell needs a Unix PTY and process groups; the hub runs on Linux
// (and macOS for development).
type proc struct {
	pty    *os.File
	exited chan struct{}
}

func startProc(string, string, []string, uint16, uint16) (*proc, error) {
	return nil, errors.New("shell: the web shell is not supported on Windows")
}

func (p *proc) resize(uint16, uint16) error { return errors.New("shell: not supported on Windows") }

func (p *proc) terminate(time.Duration, *slog.Logger) {}
