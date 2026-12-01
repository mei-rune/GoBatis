package daemon

import (
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultPort 是后台服务默认监听的端口。
	//
	// 和 gogenv2 的 7717 错开，两个后台服务可以同时跑。
	DefaultPort = 7719

	// DefaultIdleTimeout 是后台服务空闲多久后自动退出。
	DefaultIdleTimeout = 10 * time.Minute

	// DefaultCacheSize 是后台服务默认缓存的工程数。
	//
	// 一份缓存是一棵完整的 AST（包括依赖包），占用的内存不小，
	// 默认只留两个工程：正常开发时基本只在同一个工程里生成。
	DefaultCacheSize = 2
)

// Task 是一个生成任务，对应一次 go generate 里对 gobatis 的调用。
type Task struct {
	// Args 是命令行参数，例如 ["-annotation_prefix=gobatis", "api.go"]。
	Args []string `json:"args"`
	// Dir 是调用方的工作目录。go generate 时是包目录，相对路径的文件名、
	// GOFILE 和 goimports 都以它为准。
	Dir string `json:"dir"`
	// Env 是需要转发的环境变量（GOBATIS_* 与 GO*），后台服务可能由别的
	// 工程启动，环境变量不能直接沿用。
	Env map[string]string `json:"env,omitempty"`
}

// Response 是后台服务返回的任务结果。
type Response struct {
	// OK 表示任务成功。
	OK bool `json:"ok"`
	// Output 是任务期间写到 stdout/stderr 的全部内容。
	Output string `json:"output,omitempty"`
	// Error 是失败原因。
	Error string `json:"error,omitempty"`
	// Panic 表示失败是 panic 造成的，调用方要按 panic 处理（退出码非 0）。
	Panic bool `json:"panic,omitempty"`
}

// Health 是后台服务的状态。
type Health struct {
	OK        bool      `json:"ok"`
	PID       int       `json:"pid"`
	Version   string    `json:"version"`
	StartedAt time.Time `json:"startedAt"`
	Tasks     int64     `json:"tasks"`
	Cached    int       `json:"cached"`
	IdleSecs  float64   `json:"idleSeconds"`
}

// DaemonAddr 返回后台服务的地址。
//
// 默认是 127.0.0.1:7719，可以用 GOBATIS_DAEMON_ADDR 覆盖。
func DaemonAddr() string {
	return normalizeAddr(os.Getenv("GOBATIS_DAEMON_ADDR"))
}

// DaemonDisabled 表示是否禁用后台服务，直接在当前进程里生成。
func DaemonDisabled() bool {
	value := strings.TrimSpace(os.Getenv("GOBATIS_NO_DAEMON"))
	if value == "" {
		return false
	}
	return parseSwitch(value)
}

// normalizeAddr 把配置里的地址补全成本机地址，空值返回默认地址。
//
// 写 "127.0.0.1:7719" 是完整地址，只写 "7719" 时按本机端口处理。
func normalizeAddr(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(DefaultPort))
	}

	if !strings.Contains(s, ":") {
		return net.JoinHostPort("127.0.0.1", s)
	}
	return s
}

// baseURL 把监听地址转成 http 的基地址。
func baseURL(addr string) string {
	return "http://" + addr
}

// parseSwitch 解析开关值，和 flag 的布尔写法保持一致。
//
// GOBATIS_NO_DAEMON 写成 1/true/yes/on 表示启用，其余值都算关闭。
func parseSwitch(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
