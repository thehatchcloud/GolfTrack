//go:build unix

package backup

import "syscall"

// sysProcAttr puts Litestream in its own process group, so a Ctrl-C in the
// terminal running golftrack-pb reaches only the app, which then stops
// Litestream itself, after the server, in the right order.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
