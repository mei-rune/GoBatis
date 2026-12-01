package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

// newTestProject 建一个 GOPATH 模式的小工程：<root>/src/example.com/demo，
// 工程根目录用 .git 标记（astutil 用 GOPATH 找包，缓存用 .git 认工程）。
func newTestProject(t *testing.T) (root, pkgDir string) {
	t.Helper()

	root = t.TempDir()
	project := filepath.Join(root, "src", "example.com", "demo")
	pkgDir = filepath.Join(project, "pkg")
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GO111MODULE", "off")
	t.Setenv("GOPATH", root)
	return root, pkgDir
}

func writeTestFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// warmup 把一个文件加载进会话，并记下指纹（相当于跑完一次生成）。
func warmup(t *testing.T, cache *ParseCache, target string) *ParseSession {
	t.Helper()

	sess := cache.Acquire([]string{target})
	if _, err := sess.Ctx.LoadFile(target); err != nil {
		t.Fatal(err)
	}
	cache.Store(sess)
	return sess
}

func TestParseCacheReusesSession(t *testing.T) {
	_, pkgDir := newTestProject(t)
	writeTestFile(t, filepath.Join(pkgDir, "a.go"), "package pkg\n\ntype A struct{ ID int64 }\n")
	writeTestFile(t, filepath.Join(pkgDir, "b.go"), "package pkg\n\ntype B struct{ Name string }\n")

	cache := NewParseCache(2)
	target := filepath.Join(pkgDir, "a.go")
	sess := warmup(t, cache, target)

	if cache.Len() != 1 {
		t.Errorf("缓存的工程数 = %d, 期望 1", cache.Len())
	}
	if again := cache.Acquire([]string{target}); again.Ctx != sess.Ctx {
		t.Error("源文件没变，应该复用同一个解析上下文")
	}
}

func TestParseCacheInvalidatesOnContentChange(t *testing.T) {
	_, pkgDir := newTestProject(t)
	writeTestFile(t, filepath.Join(pkgDir, "a.go"), "package pkg\n\ntype A struct{ ID int64 }\n")
	other := filepath.Join(pkgDir, "b.go")
	writeTestFile(t, other, "package pkg\n\ntype B struct{ Name string }\n")

	cache := NewParseCache(2)
	target := filepath.Join(pkgDir, "a.go")
	sess := warmup(t, cache, target)

	// b.go 参与了解析，它变了就必须重新解析
	writeTestFile(t, other, "package pkg\n\ntype B struct {\n\tName string\n\tAge  int64\n}\n")

	if again := cache.Acquire([]string{target}); again.Ctx == sess.Ctx {
		t.Error("包里的源文件改过了，不能复用旧的解析上下文")
	}
}

func TestParseCacheInvalidatesOnNewFile(t *testing.T) {
	_, pkgDir := newTestProject(t)
	writeTestFile(t, filepath.Join(pkgDir, "a.go"), "package pkg\n\ntype A struct{ ID int64 }\n")

	cache := NewParseCache(2)
	target := filepath.Join(pkgDir, "a.go")
	sess := warmup(t, cache, target)

	// 新文件里的类型可能被引用，目录清单变了就不能复用
	writeTestFile(t, filepath.Join(pkgDir, "c.go"), "package pkg\n\ntype C struct{}\n")

	if again := cache.Acquire([]string{target}); again.Ctx == sess.Ctx {
		t.Error("包里新增了源文件，不能复用旧的解析上下文")
	}
}

func TestParseCacheIgnoresGeneratedFiles(t *testing.T) {
	_, pkgDir := newTestProject(t)
	writeTestFile(t, filepath.Join(pkgDir, "a.go"), "package pkg\n\ntype A struct{ ID int64 }\n")

	cache := NewParseCache(2)
	target := filepath.Join(pkgDir, "a.go")
	sess := warmup(t, cache, target)

	// 生成出来的文件不参与解析，重写它们不能让缓存在每次生成后都失效
	writeTestFile(t, filepath.Join(pkgDir, "a.gobatis.go"), "package pkg\n")
	writeTestFile(t, filepath.Join(pkgDir, "extra-gen.go"), "package pkg\n")
	writeTestFile(t, filepath.Join(pkgDir, "a_test.go"), "package pkg\n")

	if again := cache.Acquire([]string{target}); again.Ctx != sess.Ctx {
		t.Error("生成文件和测试文件不该让解析缓存失效")
	}
}

func TestParseCacheDisabled(t *testing.T) {
	_, pkgDir := newTestProject(t)
	writeTestFile(t, filepath.Join(pkgDir, "a.go"), "package pkg\n\ntype A struct{ ID int64 }\n")

	cache := NewParseCache(0)
	target := filepath.Join(pkgDir, "a.go")

	first := warmup(t, cache, target)
	second := cache.Acquire([]string{target})
	if second.Ctx == first.Ctx {
		t.Error("缓存被禁用时每次都应该用新的解析上下文")
	}
	if cache.Len() != 0 {
		t.Errorf("缓存的工程数 = %d, 期望 0", cache.Len())
	}
}

func TestParseCacheClearAndDrop(t *testing.T) {
	_, pkgDir := newTestProject(t)
	writeTestFile(t, filepath.Join(pkgDir, "a.go"), "package pkg\n\ntype A struct{ ID int64 }\n")

	cache := NewParseCache(2)
	target := filepath.Join(pkgDir, "a.go")
	sess := warmup(t, cache, target)

	// panic 里丢掉缓存后不能复用
	cache.Clear()
	if cache.Len() != 0 {
		t.Errorf("Clear 之后缓存的工程数 = %d, 期望 0", cache.Len())
	}
	if again := cache.Acquire([]string{target}); again.Ctx == sess.Ctx {
		t.Error("Clear 之后应该重新解析")
	}

	// Release(true) 只丢掉自己那一份
	another := warmup(t, cache, target)
	another.Release(true)
	if cache.Len() != 0 {
		t.Errorf("Release(true) 之后缓存的工程数 = %d, 期望 0", cache.Len())
	}
}

func TestProjectKey(t *testing.T) {
	root, pkgDir := newTestProject(t)
	writeTestFile(t, filepath.Join(pkgDir, "a.go"), "package pkg\n")

	other := filepath.Join(root, "src", "example.com", "other")
	if err := os.MkdirAll(other, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(other, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(other, "b.go"), "package other\n")

	key1 := projectKey([]string{filepath.Join(pkgDir, "a.go")})
	key2 := projectKey([]string{filepath.Join(other, "b.go")})
	if key1 == "" || key2 == "" {
		t.Fatalf("工程标识为空: %q %q", key1, key2)
	}
	if key1 == key2 {
		t.Errorf("两个工程算出了同一个标识: %q", key1)
	}
	if filepath.Base(key1) != "demo" {
		t.Errorf("工程标识 = %q, 期望是工程根目录 demo", key1)
	}
}
