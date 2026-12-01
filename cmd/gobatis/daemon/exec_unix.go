//go:build !windows

package daemon

import "os"

// daemonExecutable 返回启动后台服务要用的可执行文件。
//
// 非 Windows 平台上运行中的文件可以被替换，直接用当前二进制即可。
func daemonExecutable() (string, error) {
	return os.Executable()
}
