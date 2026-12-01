package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const demoSource = `package pkg

import "context"

type User struct {
	TableName struct{} ` + "`json:\"-\" xorm:\"users\"`" + `
	ID        int64    ` + "`json:\"id\" xorm:\"id pk autoincr\"`" + `
	Name      string   ` + "`json:\"name\" xorm:\"name\"`" + `
}

type UserDao interface {
	// @default SELECT * FROM <tablename type="User" /> WHERE id = #{id}
	Get(ctx context.Context, id int64) (*User, error)
}
`

// TestRunnerSharesParseContext 验证后台服务里第二次生成真的复用了上一次的
// 解析结果：astutil 每次加载包都会打一行 "load package -"，第二次不该再有。
func TestRunnerSharesParseContext(t *testing.T) {
	_, pkgDir := newTestProject(t)
	writeTestFile(t, filepath.Join(pkgDir, "dao.go"), demoSource)

	task := Task{Args: []string{"dao.go"}, Dir: pkgDir, Env: ForwardedEnv()}
	runner := NewRunner(2)

	first, err := runner.Run(task)
	if err != nil {
		t.Fatalf("第一次生成失败: %v\n%s", err, first)
	}
	if !strings.Contains(first, "load package") {
		t.Fatalf("第一次生成应该加载包，输出: %s", first)
	}
	if runner.cache.Len() != 1 {
		t.Errorf("缓存的工程数 = %d, 期望 1", runner.cache.Len())
	}

	generated := filepath.Join(pkgDir, "dao.gobatis.go")
	firstOutput, err := os.ReadFile(generated)
	if err != nil {
		t.Fatal(err)
	}

	second, err := runner.Run(task)
	if err != nil {
		t.Fatalf("第二次生成失败: %v\n%s", err, second)
	}
	if strings.Contains(second, "load package") {
		t.Errorf("第二次生成应该复用解析缓存，不该再加载包，输出: %s", second)
	}

	secondOutput, err := os.ReadFile(generated)
	if err != nil {
		t.Fatal(err)
	}
	if string(firstOutput) != string(secondOutput) {
		t.Error("复用解析上下文之后产物变了")
	}

	// 关掉缓存（等于改造前每次重新解析），产物必须一模一样
	fresh := NewRunner(0)
	if _, err := fresh.Run(task); err != nil {
		t.Fatal(err)
	}
	freshOutput, err := os.ReadFile(generated)
	if err != nil {
		t.Fatal(err)
	}
	if string(firstOutput) != string(freshOutput) {
		t.Error("共享解析上下文和每次重新解析的产物不一致")
	}
}

// TestRunnerRereadsAfterSourceChange 验证源文件改了之后缓存确实失效。
func TestRunnerRereadsAfterSourceChange(t *testing.T) {
	_, pkgDir := newTestProject(t)
	writeTestFile(t, filepath.Join(pkgDir, "dao.go"), demoSource)

	task := Task{Args: []string{"dao.go"}, Dir: pkgDir, Env: ForwardedEnv()}
	runner := NewRunner(2)
	if _, err := runner.Run(task); err != nil {
		t.Fatal(err)
	}

	generated := filepath.Join(pkgDir, "dao.gobatis.go")
	before, err := os.ReadFile(generated)
	if err != nil {
		t.Fatal(err)
	}

	// 改掉默认 SQL，生成结果里会跟着变
	writeTestFile(t, filepath.Join(pkgDir, "dao.go"), strings.Replace(demoSource,
		"SELECT * FROM", "SELECT id, name FROM", 1))

	out, err := runner.Run(task)
	if err != nil {
		t.Fatalf("改完源文件后生成失败: %v\n%s", err, out)
	}
	if !strings.Contains(out, "load package") {
		t.Errorf("源文件改过之后应该重新解析，输出: %s", out)
	}

	after, err := os.ReadFile(generated)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) == string(after) {
		t.Error("源文件加了字段，产物应该跟着变")
	}
}

func TestRunWithFallbackRetriesWithFreshContext(t *testing.T) {
	cache := NewParseCache(2)

	attempts := 0
	err := runWithFallback(cache, func(c *ParseCache) error {
		attempts++
		switch attempts {
		case 1:
			if c != cache {
				t.Error("第一次尝试应该用共享缓存")
			}
			panic("boom")
		case 2:
			if c != nil {
				t.Error("重试应该用全新的解析上下文")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("重试成功后不该返回错误: %v", err)
	}
	if attempts != 2 {
		t.Errorf("尝试次数 = %d, 期望 2", attempts)
	}
}

func TestRunWithFallbackGivesUpWhenPanicRepeats(t *testing.T) {
	cache := NewParseCache(2)

	attempts := 0
	func() {
		defer func() {
			if rec := recover(); rec == nil {
				t.Error("两次都 panic 时应该把 panic 抛回去")
			}
		}()
		runWithFallback(cache, func(*ParseCache) error {
			attempts++
			panic("boom")
		})
	}()

	if attempts != 2 {
		t.Errorf("尝试次数 = %d, 期望 2", attempts)
	}
}

func TestRunWithFallbackReturnsError(t *testing.T) {
	want := errors.New("生成失败")
	if err := runWithFallback(NewParseCache(2), func(*ParseCache) error { return want }); !errors.Is(err, want) {
		t.Errorf("err = %v, 期望 %v", err, want)
	}
}

func TestRunWithFallbackWithoutCache(t *testing.T) {
	attempts := 0
	err := runWithFallback(nil, func(c *ParseCache) error {
		if c != nil {
			t.Error("没有缓存时不该传缓存进去")
		}
		attempts++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Errorf("尝试次数 = %d, 期望 1（没有缓存时不重试）", attempts)
	}
}

func TestForwardedEnvKeepsGobatisSwitch(t *testing.T) {
	t.Setenv("gobatis_check", "true")
	t.Setenv("GOBATIS_NO_DAEMON", "1")
	t.Setenv("GOPATH", "/tmp/gopath")
	t.Setenv("NOT_RELATED", "x")

	env := ForwardedEnv()
	if env["gobatis_check"] != "true" {
		t.Error("小写的 gobatis_check 开关没有转发，后台服务会读不到")
	}
	if env["GOBATIS_NO_DAEMON"] != "1" {
		t.Error("GOBATIS_ 开头的环境变量没有转发")
	}
	if env["GOPATH"] != "/tmp/gopath" {
		t.Error("GO* 环境变量没有转发")
	}
	if _, ok := env["NOT_RELATED"]; ok {
		t.Error("无关的环境变量不该转发")
	}
}

// panic 要能被识别出来：调用方据此返回非 0 退出码，和改造前「直接崩掉」一致。
func TestCaptureConvertsPanicToPanicError(t *testing.T) {
	output, err := capture(func() error {
		panic("boom")
	})
	if err == nil {
		t.Fatal("panic 应该变成错误")
	}

	var panicked *PanicError
	if !errors.As(err, &panicked) {
		t.Fatalf("err 类型 = %T, 期望 *PanicError", err)
	}
	if panicked.Value != "boom" {
		t.Errorf("panic 值 = %v, 期望 boom", panicked.Value)
	}
	if len(panicked.Stack) == 0 {
		t.Error("应该记下调用栈")
	}
	_ = output
}

// 从后台服务回来的 panic 只有文字，没有栈。
func TestPanicErrorRemote(t *testing.T) {
	err := &PanicError{Remote: "生成过程中 panic: boom"}
	if err.Error() != "生成过程中 panic: boom" {
		t.Errorf("Error() = %q", err.Error())
	}
}
