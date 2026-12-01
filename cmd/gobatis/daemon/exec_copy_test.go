package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestCopyExecutableKeepsModTime(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.exe")
	if err := os.WriteFile(src, []byte("fake binary"), 0755); err != nil {
		t.Fatal(err)
	}

	want := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(src, want, want); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(dir, "dst.exe")
	if err := copyExecutable(src, dst); err != nil {
		t.Fatalf("复制失败: %v", err)
	}

	content, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "fake binary" {
		t.Errorf("复制出来的内容 = %q", content)
	}

	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	// 版本号是用「大小 + mtime」算的，mtime 变了后台服务会以为版本不一致、反复重启
	if diff := info.ModTime().Sub(want); diff > time.Second || diff < -time.Second {
		t.Errorf("mtime = %v, 期望 %v", info.ModTime(), want)
	}

	if runtime.GOOS != "windows" {
		if info.Mode().Perm()&0700 != 0700 {
			t.Errorf("权限 = %v, 缺少执行位", info.Mode().Perm())
		}
	}
}

func TestRemoveStaleCopies(t *testing.T) {
	dir := t.TempDir()

	keep := filepath.Join(dir, copyPrefix+"new-amd64.exe")
	stale := []string{
		filepath.Join(dir, copyPrefix+"old-amd64.exe"),
		filepath.Join(dir, copyPrefix+"older-amd64.exe"),
	}
	other := filepath.Join(dir, "unrelated.exe")

	for _, name := range append([]string{keep, other}, stale...) {
		if err := os.WriteFile(name, []byte("x"), 0755); err != nil {
			t.Fatal(err)
		}
	}

	removeStaleCopies(dir, keep)

	if _, err := os.Stat(keep); err != nil {
		t.Errorf("正在用的副本被删掉了: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("不是副本的文件被删掉了: %v", err)
	}
	for _, name := range stale {
		if _, err := os.Stat(name); err == nil {
			t.Errorf("旧副本 %s 没有被清掉", filepath.Base(name))
		}
	}
}

func TestFileSafe(t *testing.T) {
	cases := map[string]string{
		"":              "unknown",
		"v1.2.3":        "v1.2.3",
		"a/b:c*d?e":     "a_b_c_d_e",
		"dev-<1>-|2|":   "dev-_1_-_2_",
		`back\slash`:    "back_slash",
		`quote"and<gt>`: "quote_and_gt_",
	}
	for input, want := range cases {
		if got := fileSafe(input); got != want {
			t.Errorf("fileSafe(%q) = %q, 期望 %q", input, got, want)
		}
	}
}
