//go:build !unix

package backup

import "syscall"

func sysProcAttr() *syscall.SysProcAttr { return nil }
