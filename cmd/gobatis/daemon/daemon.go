package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sync/atomic"
	"syscall"
	"time"
)

// Options 是后台服务的启动参数。
type Options struct {
	// CacheSize 是缓存的工程数，<=0 表示不缓存。
	CacheSize int
	// Idle 是空闲多久后自动退出，<=0 表示不自动退出。
	Idle time.Duration
	// LogPath 是日志文件，为空时写标准的 stderr。
	LogPath string
}

type daemon struct {
	runner  *Runner
	addr    string
	idle    time.Duration
	started time.Time

	tasks    int64
	inflight int64
	last     int64 // 最近一次请求的时间，unixnano

	stop chan string
}

// RunDaemon 是 `gobatis daemon` 子命令的入口。
func RunDaemon(args []string) error {
	defaultAddr := DaemonAddr()

	fset := flag.NewFlagSet("daemon", flag.ContinueOnError)
	addr := fset.String("addr", defaultAddr, "监听地址，默认 "+defaultAddr)
	idle := fset.Duration("idle", DefaultIdleTimeout, "空闲多久后自动退出")
	cacheSize := fset.Int("cache", DefaultCacheSize, "缓存几个工程的解析结果，0 表示不缓存")
	logPath := fset.String("log", "", "把日志写到指定文件（默认写标准错误：被调用方拉起时由它重定向到 daemon.log）")
	if err := fset.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	closer, err := setupLog(*logPath)
	if err != nil {
		return err
	}
	if closer != nil {
		defer closer.Close()
	}

	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		// 端口被占用时，如果已经有一个后台服务在跑，当前实例默默退出即可。
		if health, herr := probeHealth(*addr); herr == nil {
			log.Printf("[gobatis] 后台服务已在 %s 运行(pid=%d)，当前实例退出", *addr, health.PID)
			return nil
		}
		return fmt.Errorf("监听 %s: %w", *addr, err)
	}

	log.Printf("[gobatis] 后台服务启动: %s (pid=%d, 空闲 %s 后退出)", *addr, os.Getpid(), *idle)
	return Serve(listener, Options{CacheSize: *cacheSize, Idle: *idle})
}

// Serve 在给定的监听器上提供服务，直到收到退出请求或空闲超时。
func Serve(listener net.Listener, opt Options) error {
	d := &daemon{
		runner:  NewRunner(opt.CacheSize),
		addr:    listener.Addr().String(),
		idle:    opt.Idle,
		started: time.Now(),
		stop:    make(chan string, 1),
	}
	d.touch()

	server := &http.Server{Handler: d.routes()}
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)

	ticker := idleTicker(opt.Idle)
	if ticker != nil {
		defer ticker.Stop()
	}

	// 没有空闲限制时用 nil 通道，select 会一直阻塞在它上面。
	var idleC <-chan time.Time
	if ticker != nil {
		idleC = ticker.C
	}

	reason := ""
loop:
	for {
		select {
		case err := <-serveErr:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			break loop
		case <-signals:
			reason = "收到退出信号"
			break loop
		case why := <-d.stop:
			reason = why
			break loop
		case <-idleC:
			if atomic.LoadInt64(&d.inflight) == 0 && d.idleFor() >= opt.Idle {
				reason = fmt.Sprintf("空闲 %s，自动退出", opt.Idle)
				break loop
			}
		}
	}

	log.Printf("[gobatis] 后台服务退出: %s（共处理 %d 个任务）", reason, atomic.LoadInt64(&d.tasks))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return server.Shutdown(ctx)
}

// idleTicker 按空闲时长决定检查周期。
func idleTicker(idle time.Duration) *time.Ticker {
	if idle <= 0 {
		return nil
	}

	interval := idle / 10
	if interval < 200*time.Millisecond {
		interval = 200 * time.Millisecond
	}
	if interval > 30*time.Second {
		interval = 30 * time.Second
	}
	return time.NewTicker(interval)
}

func (d *daemon) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", d.handleHealth)
	mux.HandleFunc("/generate", d.handleGenerate)
	mux.HandleFunc("/shutdown", d.handleShutdown)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "可用的接口: POST /generate, GET /healthz, POST /shutdown",
		})
	})
	return mux
}

func (d *daemon) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, Health{
		OK:        true,
		PID:       os.Getpid(),
		Version:   version(),
		StartedAt: d.started,
		Tasks:     atomic.LoadInt64(&d.tasks),
		Cached:    d.runner.cache.Len(),
		IdleSecs:  d.idleFor().Seconds(),
	})
}

func (d *daemon) handleGenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, Response{Error: "只支持 POST"})
		return
	}

	d.touch()
	atomic.AddInt64(&d.inflight, 1)
	defer atomic.AddInt64(&d.inflight, -1)

	var task Task
	decoder := json.NewDecoder(io.LimitReader(r.Body, 8<<20))
	if err := decoder.Decode(&task); err != nil {
		writeJSON(w, http.StatusBadRequest, Response{Error: "解析请求: " + err.Error()})
		return
	}

	output, err := d.runner.Run(task)
	atomic.AddInt64(&d.tasks, 1)
	d.touch()

	resp := Response{OK: err == nil, Output: output}
	if err != nil {
		resp.Error = err.Error()

		var panicked *PanicError
		if errors.As(err, &panicked) {
			resp.Panic = true
			log.Printf("[gobatis] 任务 panic(%v): %v\n%s", task.Args, panicked.Value, panicked.Stack)
		} else {
			log.Printf("[gobatis] 任务失败(%v): %v", task.Args, err)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *daemon) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "只支持 POST"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	select {
	case d.stop <- "收到 shutdown 请求":
	default:
	}
}

func (d *daemon) touch() {
	atomic.StoreInt64(&d.last, time.Now().UnixNano())
}

func (d *daemon) idleFor() time.Duration {
	last := atomic.LoadInt64(&d.last)
	if last == 0 {
		return 0
	}
	return time.Since(time.Unix(0, last))
}

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

// version 是后台服务对外声明的版本，用来发现「后台服务是旧二进制」的情况。
//
// 用模块信息构建时它就是 GoBatis 的版本号；用 GOPATH 模式直接构建
// cmd/gobatis 时拿不到模块版本，退化成二进制的大小和修改时间：这样重新构建
// 之后，还在后台跑着的旧服务会被自动重启，而不是继续用旧代码。
func version() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" && v != "unknown" {
			return v
		}
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				revision := setting.Value
				if len(revision) > 12 {
					revision = revision[:12]
				}
				return revision
			}
		}
	}

	exe, err := os.Executable()
	if err != nil {
		return "unknown"
	}
	info, err := os.Stat(exe)
	if err != nil {
		return "unknown"
	}
	return fmt.Sprintf("dev-%x-%x", info.Size(), info.ModTime().Unix())
}

// setupLog 把日志写到文件。
//
// 默认不写文件：被调用方拉起时，它的 stderr 已经被重定向到 daemon.log；
// 手动在终端里跑 `gobatis daemon` 时，日志直接留在终端上更直观。
func setupLog(path string) (io.Closer, error) {
	if path == "" {
		return nil, nil
	}

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, err
	}
	log.SetOutput(f)
	return f, nil
}

// defaultLogPath 返回后台服务默认的日志文件。
func defaultLogPath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "gobatis", "daemon.log")
}
