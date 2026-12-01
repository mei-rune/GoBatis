package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/runner-mei/GoBatis/cmd/gobatis/daemon"
)

// 用法：
//
//	gobatis [选项] <filename>...   生成 *.gobatis.go（go generate 调的就是它）
//	gobatis daemon [选项]          后台服务，解析结果跨任务复用（由生成命令自动拉起）
//	gobatis status                 查看后台服务的状态
//	gobatis stop                   停止后台服务
func main() {
	args := os.Args[1:]

	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "daemon":
			if err := daemon.RunDaemon(args[1:]); err != nil {
				log.Fatalln(err)
			}
			return
		case "status":
			if err := daemon.PrintStatus(); err != nil {
				log.Println(err)
			}
			return
		case "stop":
			if err := daemon.Stop(); err != nil {
				log.Println(err)
			}
			return
		case "help":
			usage()
			return
		}
	}

	if len(args) == 0 {
		usage()
		return
	}

	if err := daemon.RunGenerate(args); err != nil {
		log.Println(err)

		// 以前 panic 会直接把进程带走（退出码 2），别因为多了一层后台服务
		// 就把这种失败吞成「生成成功」。
		var panicked *daemon.PanicError
		if errors.As(err, &panicked) {
			os.Exit(2)
		}
	}
}

func usage() {
	fmt.Fprint(os.Stdout, `用法:
  gobatis [选项] <filename>...   生成 *.gobatis.go（go generate 调的就是它）
  gobatis daemon [选项]          后台服务，解析结果跨任务复用（由生成命令自动拉起）
  gobatis status                 查看后台服务的状态
  gobatis stop                   停止后台服务

选项:
  -annotation_prefix=前缀   只在带这个前缀的注解上生成，例如 -annotation_prefix=gobatis
  -tag=名字                 字段标签用的名字，默认 xorm
  -db_compatibility=bool    是否按数据库兼容模式生成，默认 true

环境变量:
  GOBATIS_DAEMON_ADDR   后台服务地址，默认 127.0.0.1:7719
  GOBATIS_NO_DAEMON     设为 1 时不用后台服务，每次都在当前进程里解析
`)
}
