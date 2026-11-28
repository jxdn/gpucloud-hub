//go:build !linux

package shell

// killSession is a no-op where there is no /proc (macOS development). Jobs
// still get SIGHUP from bash; only one that ignores it can outlive the session.
func killSession(int) {}
