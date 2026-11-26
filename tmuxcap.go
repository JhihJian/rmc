package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// tmuxCacheTTL 控制「目标设备是否装了 tmux」的缓存时间。
// 装完 tmux 后最多一个 TTL 内仍会走降级路径，60 秒后自动纠正。
const tmuxCacheTTL = 60 * time.Second

type tmuxEntry struct {
	has bool
	at  time.Time
}

// tmuxCapability 缓存每台设备的 tmux 可用性，避免每次执行都多一次 SSH 往返。
type tmuxCapability struct {
	mu      sync.Mutex
	entries map[string]tmuxEntry

	// now 与 detect 允许测试注入，生产环境使用默认实现。
	now    func() time.Time
	detect func(context.Context, string) (bool, error)
}

func newTmuxCapability() *tmuxCapability {
	c := &tmuxCapability{
		entries: make(map[string]tmuxEntry),
		now:     time.Now,
	}
	c.detect = detectTmuxRemote
	return c
}

// Has 返回目标设备是否可用 tmux。检测失败（主机不可达等）返回错误，
// 调用方应把错误上抛而不是降级，避免把连接问题误判成能力缺失。
func (c *tmuxCapability) Has(ctx context.Context, host string) (bool, error) {
	c.mu.Lock()
	if e, ok := c.entries[host]; ok && c.now().Sub(e.at) < tmuxCacheTTL {
		c.mu.Unlock()
		return e.has, nil
	}
	c.mu.Unlock()

	has, err := c.detect(ctx, host)
	if err != nil {
		return false, err
	}

	c.mu.Lock()
	c.entries[host] = tmuxEntry{has: has, at: c.now()}
	c.mu.Unlock()
	return has, nil
}

// Invalidate 让某台设备的缓存失效，用于刚装完 tmux 的场景。
func (c *tmuxCapability) Invalidate(host string) {
	c.mu.Lock()
	delete(c.entries, host)
	c.mu.Unlock()
}

// detectTmuxRemote 通过一次 SSH 调用判断远端是否有 tmux。
func detectTmuxRemote(ctx context.Context, host string) (bool, error) {
	stdout, stderr, code, err := runSSH(ctx, host, DetectTmuxScript())
	if err != nil {
		return false, fmt.Errorf("检测 %s 的 tmux 能力失败: %w", host, err)
	}
	if code != 0 {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = strings.TrimSpace(stdout)
		}
		return false, fmt.Errorf("检测 %s 的 tmux 能力失败，远端退出码 %d: %s", host, code, msg)
	}
	return strings.Contains(stdout, "yes"), nil
}
