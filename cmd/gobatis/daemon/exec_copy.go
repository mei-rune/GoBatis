package daemon

import (
	"io"
	"os"
	"path/filepath"
	"strings"
)

// copyPrefix 是后台服务副本文件名的前缀。
//
// 副本按版本命名（gobatis-<版本>-<GOARCH>.exe），升级二进制就会出现新的名字，
// 旧副本在下次启动时清掉。
const copyPrefix = "gobatis-"

// copyExecutable 把可执行文件 src 复制到 dst，并保留修改时间。
//
// 保留 mtime 是为了让副本的版本号和原文件一致：没有注入版本号时
// version() 用「大小 + mtime」算版本，副本的 mtime 一变，客户端和
// 后台服务就会一直认为版本不匹配、反复重启。
func copyExecutable(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	// 先写临时文件再改名，避免复制到一半被当成可用的副本。
	out, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	defer os.Remove(tmp)

	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}

	if err := os.Chmod(tmp, info.Mode().Perm()|0700); err != nil {
		return err
	}
	if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// removeStaleCopies 删掉 dir 里除 keep 之外的后台服务副本。
//
// 正在运行的那份在 Windows 上删不掉，忽略错误即可——下次启动时还会再试。
func removeStaleCopies(dir, keep string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, copyPrefix) {
			continue
		}
		if !strings.HasSuffix(strings.ToLower(name), ".exe") {
			continue
		}
		if path := filepath.Join(dir, name); path != keep {
			os.Remove(path)
		}
	}
}

// fileSafe 去掉文件名里不能用的字符。
func fileSafe(version string) string {
	if version == "" {
		return "unknown"
	}
	return strings.Map(func(r rune) rune {
		switch r {
		case '\\', '/', ':', '*', '?', '"', '<', '>', '|':
			return '_'
		}
		return r
	}, version)
}
