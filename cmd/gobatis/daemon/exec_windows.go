//go:build windows

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// daemonExecutable 返回启动后台服务要用的可执行文件。
//
// Windows 上正在运行的程序文件是被锁住的：如果直接用安装目录里的 gobatis.exe
// 跑后台服务，之后 `go install`、构建脚本删掉或替换这个文件都会报
// "Access is denied"（build 脚本先 rm 再 install 时尤其明显），得等后台服务
// 空闲退出才能继续。所以把当前二进制复制一份到缓存目录，用副本启动，
// 安装目录里的文件随时都能被替换。
//
// 复制失败时退回原路径：功能不受影响，只是安装目录会被锁到空闲退出。
func daemonExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}

	dir := logDir()
	if dir == "" {
		return exe, nil
	}

	target := filepath.Join(dir, fmt.Sprintf("%s%s-%s.exe", copyPrefix, fileSafe(version()), runtime.GOARCH))
	if info, err := os.Stat(target); err == nil && info.Size() > 0 {
		removeStaleCopies(dir, target)
		return target, nil
	}

	if err := copyExecutable(exe, target); err != nil {
		return exe, nil
	}

	removeStaleCopies(dir, target)
	return target, nil
}
