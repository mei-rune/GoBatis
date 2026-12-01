package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Client 是后台服务的调用方。
type Client struct {
	// Addr 是后台服务的地址。
	Addr string
	// Version 是当前二进制的版本，和后台服务不一致时会重启它。
	Version string
	// StartTimeout 是等待后台服务就绪的时间。
	StartTimeout time.Duration
	// Disabled 为 true 时不使用后台服务，直接在进程内生成。
	Disabled bool

	http *http.Client
}

// NewClient 创建后台服务客户端。
//
// 地址和开关都来自环境变量：GOBATIS_DAEMON_ADDR / GOBATIS_NO_DAEMON，
// 没有设置时用默认地址和「启用」。
func NewClient() *Client {
	return &Client{
		Addr:         DaemonAddr(),
		Version:      version(),
		StartTimeout: 30 * time.Second,
		Disabled:     DaemonDisabled(),
		http:         &http.Client{},
	}
}

// Do 把任务交给后台服务：没启动就启动它，版本不一致就重启它。
func (c *Client) Do(task Task) (*Response, error) {
	health, err := c.Health()
	if err != nil {
		if err := c.Start(); err != nil {
			return nil, err
		}
	} else if health.Version != c.Version {
		log.Printf("[gobatis] 后台服务版本(%s)与当前二进制(%s)不一致，重启", health.Version, c.Version)
		c.Shutdown()
		if err := c.Start(); err != nil {
			return nil, err
		}
	}
	return c.post(task)
}

// Health 探测后台服务。
func (c *Client) Health() (*Health, error) {
	return probeHealthTimeout(c.Addr, time.Second)
}

// Shutdown 让后台服务退出。
func (c *Client) Shutdown() error {
	req, err := http.NewRequest(http.MethodPost, baseURL(c.Addr)+"/shutdown", nil)
	if err != nil {
		return err
	}

	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	// 等端口释放，避免紧接着启动时抢不到监听。
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := c.Health(); err != nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New("后台服务没有在 10s 内退出")
}

// Start 拉起后台服务并等待它可用。
func (c *Client) Start() error {
	// Windows 上后台服务要从副本启动，否则安装目录里的二进制会被锁住，
	// 构建脚本删不掉（详见 daemonExecutable）。
	exe, err := daemonExecutable()
	if err != nil {
		return err
	}

	args := []string{"daemon", "-addr", c.Addr}
	cmd := exec.Command(exe, args...)
	cmd.Env = os.Environ()
	cmd.SysProcAttr = detachSysProcAttr()
	if dir := logDir(); dir != "" {
		// 后台服务的当前目录不跟着调用方走，免得调用方删目录时被占用。
		cmd.Dir = dir
	}

	logFile, err := openDaemonLog()
	if err == nil && logFile != nil {
		defer logFile.Close()
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动后台服务 %s: %w", exe, err)
	}

	// 等它退出是为了发现「刚启动就挂了」（比如端口被别的程序占着），
	// 顺便回收进程；它正常活着时这个 goroutine 一直挂着，不影响使用。
	exited := make(chan struct{}, 1)
	go func() {
		cmd.Wait()
		exited <- struct{}{}
	}()

	deadline := time.Now().Add(c.StartTimeout)
	childExited := false
	for {
		if !childExited {
			select {
			case <-exited:
				childExited = true
			default:
			}
		}

		health, err := c.Health()
		if err == nil {
			if health.Version != c.Version {
				return fmt.Errorf("后台服务版本 %q 与当前二进制 %q 不一致", health.Version, c.Version)
			}
			return nil
		}

		if childExited {
			return fmt.Errorf("后台服务启动后立即退出（%s 可能被占用），日志: %s", c.Addr, defaultLogPath())
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("后台服务没有在 %s 内就绪(%v)，日志: %s", c.StartTimeout, err, defaultLogPath())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (c *Client) post(task Task) (*Response, error) {
	body, err := json.Marshal(task)
	if err != nil {
		return nil, err
	}

	resp, err := c.http.Post(baseURL(c.Addr)+"/generate", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		content, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("后台服务返回 %s: %s", resp.Status, strings.TrimSpace(string(content)))
	}

	var result Response
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

// RunGenerate 是 gobatis 生成命令的入口。
//
// 优先把任务交给后台服务，让解析结果可以在多次调用之间复用；
// 后台服务不可用（被禁用了、起不来、连不上）时退回进程内生成。
func RunGenerate(args []string) error {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}

	task := Task{Args: args, Dir: dir, Env: ForwardedEnv()}

	client := NewClient()
	if !client.Disabled {
		result, err := client.Do(task)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[gobatis] 后台服务不可用(%v)，改为进程内生成\n", err)
		} else {
			if result.Output != "" {
				fmt.Fprint(os.Stdout, result.Output)
			}
			if !result.OK {
				if result.Panic {
					// 后台服务里 panic 了：原样当 panic 处理（调用方据此返回非 0 退出码），
					// 但栈已经留在后台服务的日志里了。
					return &PanicError{Remote: result.Error}
				}
				return errors.New(result.Error)
			}
			return nil
		}
	}

	return RunLocal(task)
}

// Stop 是 `gobatis stop` 子命令的入口。
func Stop() error {
	client := NewClient()
	if _, err := client.Health(); err != nil {
		fmt.Println("后台服务没有在运行")
		return nil
	}
	if err := client.Shutdown(); err != nil {
		return err
	}
	fmt.Println("后台服务已退出")
	return nil
}

// PrintStatus 是 `gobatis status` 子命令的入口。
func PrintStatus() error {
	client := NewClient()
	health, err := client.Health()
	if err != nil {
		fmt.Printf("后台服务没有在运行 (%v)\n", err)
		return nil
	}

	fmt.Printf("地址: %s\n进程: %d\n版本: %s\n启动于: %s\n已处理任务: %d\n缓存的工程数: %d\n空闲: %.1fs\n",
		client.Addr, health.PID, health.Version, health.StartedAt.Format(time.DateTime),
		health.Tasks, health.Cached, health.IdleSecs)
	return nil
}

// probeHealthTimeout 探测后台服务。
func probeHealthTimeout(addr string, timeout time.Duration) (*Health, error) {
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(baseURL(addr) + "/healthz")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("后台服务返回 %s", resp.Status)
	}

	var health Health
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		return nil, err
	}
	return &health, nil
}

// probeHealth 探测后台服务，默认 1s 超时。
func probeHealth(addr string) (*Health, error) {
	return probeHealthTimeout(addr, time.Second)
}

// openDaemonLog 打开后台服务的日志文件，用于接收子进程的输出。
func openDaemonLog() (*os.File, error) {
	path := defaultLogPath()
	if path == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
}

// logDir 返回后台服务拉起时使用的工作目录。
func logDir() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	dir = filepath.Join(dir, "gobatis")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return ""
	}
	return dir
}
