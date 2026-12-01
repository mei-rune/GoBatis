//go:build windows

package daemon

import "syscall"

const (
	// Windows 上 syscall 只定义了 CREATE_NEW_PROCESS_GROUP，另两个按 winbase.h 补上。
	detachedProcess       = 0x00000008
	createNewProcessGroup = 0x00000200
)

// detachSysProcAttr 让后台服务脱离调用方的控制台，
// 这样 go generate 退出后它不会跟着退出。
func detachSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: detachedProcess | createNewProcessGroup,
	}
}
