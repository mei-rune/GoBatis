//go:build !windows

package daemon

import "syscall"

// detachSysProcAttr 让后台服务进入新的会话，
// 这样调用方退出（或收到 Ctrl+C）时它不会跟着退出。
func detachSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
