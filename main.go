// Package main 提供一个基于 SSH + tmux 的 stdio MCP 服务。
//
// 设计边界：本程序不含任何通道协议。SSH 负责传输与认证，tmux 负责会话存活与
// 可观测性。进程本身无状态，所有状态都在目标机的 tmux 里。
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	// stdio 传输要求 stdout 只承载协议消息，日志一律写 stderr。
	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &Server{in: os.Stdin, out: os.Stdout}
	if err := srv.Serve(ctx); err != nil {
		log.Fatalf("serve: %v", err)
	}
}
