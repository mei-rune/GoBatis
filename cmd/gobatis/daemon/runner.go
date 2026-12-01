package daemon

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"

	"github.com/runner-mei/GoBatis/cmd/gobatis/generator"
)

// Runner 执行生成任务，并在任务之间共享解析缓存。
//
// 任务会被串行执行：执行过程中会切换工作目录和环境变量（生成过程依赖
// 当前目录，astutil 找包、goimports 找工具也都看它们），这些都是进程级的。
type Runner struct {
	cache *ParseCache
	mu    sync.Mutex
}

// NewRunner 创建 Runner，cacheSize 是缓存的工程数，<=0 表示不缓存。
func NewRunner(cacheSize int) *Runner {
	if cacheSize <= 0 {
		return &Runner{}
	}
	return &Runner{cache: NewParseCache(cacheSize)}
}

// Run 执行任务，返回任务期间的全部输出。生成过程中的 panic 会被拦下来
// 转成错误，避免把后台服务带走。
func (r *Runner) Run(t Task) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	restore, err := r.enter(t)
	if err != nil {
		return "", err
	}
	defer restore()

	return capture(func() error { return r.execute(t) })
}

// RunLocal 在当前进程里执行任务，输出直接写到标准的 stdout/stderr，
// panic 直接抛出（保留完整调用栈），方便没有后台服务时排查问题。
func RunLocal(t Task) error {
	r := &Runner{}

	r.mu.Lock()
	defer r.mu.Unlock()

	restore, err := r.enter(t)
	if err != nil {
		return err
	}
	defer restore()

	return r.execute(t)
}

// enter 切到任务的工作目录并应用任务的环境变量，返回恢复函数。
func (r *Runner) enter(t Task) (func(), error) {
	env := applyEnv(t.Env)

	dir, err := changeDir(t.Dir)
	if err != nil {
		env()
		return nil, err
	}

	return func() {
		dir()
		env()
	}, nil
}

func (r *Runner) execute(t Task) error {
	return runWithFallback(r.cache, func(cache *ParseCache) error {
		gen := &generator.Generator{}

		// 用 ContinueOnError：参数错误、-h 都不能让进程退出，后台服务要活下去。
		fset := flag.NewFlagSet("gobatis", flag.ContinueOnError)
		fset.SetOutput(os.Stderr)
		fset.Usage = func() {
			fmt.Fprintf(fset.Output(), "用法: gobatis [选项] <filename>...\n\n选项:\n")
			fset.PrintDefaults()
		}

		gen.Flags(fset)
		if err := fset.Parse(t.Args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}

		files := fset.Args()
		if len(files) == 0 {
			return errors.New("缺少要生成的文件名，用法: gobatis [选项] <filename>...")
		}

		sess := cache.Acquire(files)
		gen.SetParseContext(sess.Ctx)

		err := gen.Run(files)
		// 生成出错（比如注解写错了）不影响已经解析好的状态，缓存留着；
		// 只有 panic 才会在下面把缓存丢掉。
		cache.Store(sess)
		return err
	})
}

// runWithFallback 执行生成；共享解析器（cache 非空）时如果 panic，丢掉缓存、
// 换成全新解析器再跑一次。
//
// 解析上下文里同时留着多个任务的包时，包里出现同名类型、或者依赖在两次任务
// 之间被换掉，都可能让解析走到不一致的状态。全新上下文里只有本次任务的文件，
// 也就是改造前「每个进程一套上下文」时的行为，结果是对的，代价是这次要重新解析。
//
// 重试再失败就不兜了，把 panic 抛回去让调用方记录完整调用栈。
func runWithFallback(cache *ParseCache, attempt func(*ParseCache) error) (err error) {
	if cache == nil {
		return attempt(nil)
	}

	panicked := func() (rec interface{}) {
		defer func() { rec = recover() }()
		err = attempt(cache)
		return nil
	}()
	if panicked == nil {
		return err
	}

	log.Printf("[gobatis] 共享解析器生成时 panic(%v)，丢掉缓存后用全新解析器重试", panicked)
	cache.Clear()

	return attempt(nil)
}

// PanicError 表示生成过程中 panic 了。
//
// 和普通错误（注解写错、找不到文件之类）分开：普通错误原来只打一行日志、
// 退出码仍是 0；panic 会把进程带走、退出码是 2。后台服务里不能真的崩，
// 用这个类型把「这是 panic」的信息送回调用方，由它决定退出码。
type PanicError struct {
	// Value 是 recover 到的值。
	Value interface{}
	// Stack 是 panic 时的调用栈，后台服务自己的日志里会记下来。
	Stack []byte
	// Remote 是不在本地产生时的错误信息（从后台服务传回来的，没有原始栈）。
	Remote string
}

func (e *PanicError) Error() string {
	if e.Remote != "" {
		return e.Remote
	}
	return fmt.Sprintf("生成过程中 panic: %v", e.Value)
}

// capture 把任务期间写到 stdout/stderr（以及 log 包）的内容收集起来，
// 同时把 panic 转成错误。
func capture(fn func() error) (string, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return "", err
	}

	oldOut, oldErr, oldLog := os.Stdout, os.Stderr, log.Writer()
	log.SetOutput(writer)
	os.Stdout, os.Stderr = writer, writer
	defer func() {
		os.Stdout, os.Stderr = oldOut, oldErr
		log.SetOutput(oldLog)
	}()

	buf := make(chan []byte, 1)
	go func() {
		content, _ := io.ReadAll(reader)
		buf <- content
	}()

	var runErr error
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				runErr = &PanicError{Value: rec, Stack: debug.Stack()}
			}
		}()
		runErr = fn()
	}()

	writer.Close()
	output := string(<-buf)
	reader.Close()

	return output, runErr
}

// changeDir 切换工作目录，返回恢复函数。
func changeDir(dir string) (func(), error) {
	if dir == "" {
		return func() {}, nil
	}

	old, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if err := os.Chdir(dir); err != nil {
		return nil, fmt.Errorf("进入目录 %q: %w", dir, err)
	}
	return func() {
		os.Chdir(old)
	}, nil
}

// applyEnv 应用任务带来的环境变量，返回恢复函数。
func applyEnv(env map[string]string) func() {
	if len(env) == 0 {
		return func() {}
	}

	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)

	type savedEnv struct {
		name   string
		value  string
		exists bool
	}

	saved := make([]savedEnv, 0, len(names))
	for _, name := range names {
		value, exists := os.LookupEnv(name)
		saved = append(saved, savedEnv{name: name, value: value, exists: exists})
		os.Setenv(name, env[name])
	}

	return func() {
		for _, item := range saved {
			if item.exists {
				os.Setenv(item.name, item.value)
				continue
			}
			os.Unsetenv(item.name)
		}
	}
}

// ForwardedEnv 收集需要转发给后台服务的环境变量。
//
// GOBATIS_* 是工具自己的开关；gobatis_* 小写的那几个（gobatis_check 等）
// 是 generator 读的；GO* 覆盖 go generate 设置的 GOFILE、GOLINE、GOPACKAGE
// 以及 GOPATH、GO111MODULE、GOROOT、GOMODCACHE 等，astutil 找包全靠它们；
// 剩下的几个影响 goimports 的查找（PATH）和用户缓存目录。
func ForwardedEnv() map[string]string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}

		name := kv[:idx]
		if !strings.HasPrefix(name, "GO") &&
			!strings.HasPrefix(name, "gobatis_") &&
			name != "PATH" &&
			name != "HOME" &&
			name != "USERPROFILE" &&
			name != "TEMP" &&
			name != "TMP" &&
			name != "TMPDIR" {
			continue
		}
		env[name] = kv[idx+1:]
	}
	return env
}
