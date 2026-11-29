package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
)

// maxSlots 是单台主机上的最大并发窗口数。
const maxSlots = 4

// slotState 是窗口槽位的状态。
//
//	free     空闲，可直接执行新命令。
//	inFlight 调用进行中，远端脚本正在轮询该窗口。
//	orphan   调用已返回但命令可能仍在窗口里跑（超时、SSH 失败、上下文取消）。
//	         复用 orphan 只是一次尝试：窗口是否真正空闲由远端状态守卫裁决，
//	         有命令在跑则被拒绝并返回忙，本工具绝不中止运行中的命令。
type slotState int

const (
	slotFree slotState = iota
	slotInFlight
	slotOrphan
)

func (s slotState) String() string {
	switch s {
	case slotFree:
		return "free"
	case slotInFlight:
		return "running"
	default:
		return "orphan"
	}
}

// hostSlots 管理单台主机上的窗口槽位。窗口索引即槽位索引，0 到 3。
type hostSlots struct {
	mu    sync.Mutex
	slots [maxSlots]slotState
	last  int // 最近一次 exec 使用的窗口，read/kill 的默认寻址目标，-1 表示无
	// orphanCursor 是 orphan 复用尝试的轮换起点：被守卫拒绝后下次换一个，
	// 避免反复撞同一个还在运行的窗口。
	orphanCursor int
}

// slotTable 是全部主机的槽位表。每请求一个 goroutine，访问必须经 mutex。
var slotTable = struct {
	sync.Mutex
	hosts map[string]*hostSlots
}{hosts: map[string]*hostSlots{}}

func slotsFor(host string) *hostSlots {
	slotTable.Lock()
	defer slotTable.Unlock()
	m, ok := slotTable.hosts[host]
	if !ok {
		m = &hostSlots{last: -1}
		slotTable.hosts[host] = m
	}
	return m
}

// acquire 取一个窗口槽位。优先空闲窗口；没有空闲时回收最早标为 orphan 的窗口
// （复用即中止其旧命令）；全部 in-flight 则拒绝。第二个返回值表示是否为回收复用。
func (m *hostSlots) acquire() (window int, reclaim bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := 0; i < maxSlots; i++ {
		if m.slots[i] == slotFree {
			m.slots[i] = slotInFlight
			m.last = i
			return i, false
		}
	}
	for k := 0; k < maxSlots; k++ {
		i := (m.orphanCursor + k) % maxSlots
		if m.slots[i] == slotOrphan {
			m.slots[i] = slotInFlight
			m.last = i
			m.orphanCursor = (i + 1) % maxSlots
			return i, true
		}
	}
	return -1, false
}

// release 归还槽位。unknown 表示调用终态不明（SSH 失败、上下文取消等），
// 按保守原则转 orphan，由下次回收处理。
func (m *hostSlots) release(window int, state slotState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if window < 0 || window >= maxSlots {
		return
	}
	m.slots[window] = state
}

// sessionGone 把会话消失后的所有槽位复位。
func (m *hostSlots) sessionGone() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.slots {
		m.slots[i] = slotFree
	}
	m.last = -1
}

// dropWindow 窗口被显式 kill 后把对应槽位转 free。
func (m *hostSlots) dropWindow(window int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if window < 0 || window >= maxSlots {
		return
	}
	m.slots[window] = slotFree
	if m.last == window {
		m.last = -1
	}
}

// lastWindow 返回最近一次 exec 的窗口，没有则报错。
func (m *hostSlots) lastWindow() (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last < 0 {
		return 0, fmt.Errorf("本进程在该主机上还没有执行过命令，请显式指定 window（0-%d）", maxSlots-1)
	}
	return m.last, nil
}

// busyReport 生成满载时的状态表，供 agent 决定 read/kill 后重试。
func (m *hostSlots) busyReport() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	running := []string{}
	orphan := []string{}
	for i, s := range m.slots {
		switch s {
		case slotInFlight:
			running = append(running, fmt.Sprintf("window %d", i))
		case slotOrphan:
			orphan = append(orphan, fmt.Sprintf("window %d", i))
		}
	}
	var b strings.Builder
	if len(running) > 0 {
		b.WriteString("仍在执行等待返回: " + strings.Join(running, ", ") + "。")
	}
	if len(orphan) > 0 {
		b.WriteString("已超时转入后台，命令可能仍在运行: " + strings.Join(orphan, ", ") + "。")
	}
	return strings.TrimSpace(b.String())
}

// newInstanceSession 生成进程唯一的实例会话名。进程即 agent 会话边界。
func newInstanceSession() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return sessionPrefix + "00000000"
	}
	return sessionPrefix + hex.EncodeToString(b[:])
}

// instanceSession 是本进程的 tmux 会话名，整个生命周期不变。
var instanceSession = newInstanceSession()
