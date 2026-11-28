//go:build !windows

package shell

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// proc is the shell process and its PTY.
type proc struct {
	cmd    *exec.Cmd
	pty    *os.File      // the PTY master
	exited chan struct{} // closed once the shell has been reaped
}

// startProc starts restricted bash (spec 09 §10 step 3) under a new PTY.
//
// pty.StartWithSize makes bash the leader of a new session (Setsid) with the
// PTY as its controlling terminal. A session leader also leads a new process
// group whose ID is its PID, which is what terminate kills. (Setpgid on top
// of Setsid would fail with EPERM: a session leader can't change its group.)
func startProc(bash, dir string, env []string, cols, rows uint16) (*proc, error) {
	cmd := exec.Command(bash, "--restricted", "--noprofile", "--norc", "-i")
	cmd.Env = env
	cmd.Dir = dir
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		return nil, fmt.Errorf("shell: start %s: %w", bash, err)
	}
	p := &proc{cmd: cmd, pty: f, exited: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(p.exited)
	}()
	return p, nil
}

func (p *proc) resize(cols, rows uint16) error {
	return pty.Setsize(p.pty, &pty.Winsize{Cols: cols, Rows: rows})
}

// terminate ends the shell (spec 09 §10 step 6): SIGHUP to its process group
// (an interactive bash passes SIGHUP on to all its jobs), then, once bash has
// exited or after grace, SIGKILL to the group and to whatever is left in the
// session. It returns once bash has been reaped, or after reapWait. A shell
// still running after grace has its PTY master closed before the SIGKILL.
func (p *proc) terminate(grace time.Duration, log *slog.Logger) {
	pgid := p.cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGHUP)
	select {
	case <-p.exited:
	case <-time.After(grace):
		// Still running: it ignored SIGHUP, or it is blocked writing to a
		// PTY nobody drains (the browser stopped reading, so the output
		// pump is stuck). Closing the master fails those writes; otherwise
		// the killed shell can't exit until the tty drains (macOS waits for
		// that, so the reap below would time out). Its last output is lost,
		// which is fine for a shell that had to be killed.
		_ = p.pty.Close()
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	// bash puts each job in its own process group; a job that ignored
	// SIGHUP would survive the group kill. They all share bash's session.
	killSession(pgid)
	select {
	case <-p.exited:
	case <-time.After(reapWait):
		log.Error("web shell: bash not reaped after SIGKILL", slog.Int("pid", pgid))
	}
}
