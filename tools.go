package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const versionString = "0.2.0"

// tmuxCap 记录各设备是否具备 tmux，用于选择执行路径。
var tmuxCap = newTmuxCapability()

// maxTimeoutSeconds 限制单次阻塞等待上限，避免 Go 侧无限期挂住。
const maxTimeoutSeconds = 3600

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name": "exec",
			"description": "在目标设备的 tmux 会话中执行一条命令，阻塞至结束或超时，返回退出码与终端输出。" +
				"命令通过 base64 传输，可安全携带引号、$ 和换行。" +
				"无需传会话参数：本进程自动使用专属 tmux 会话，跨调用持续复用同一组窗口，人可 attach 旁观全程。" +
				"并发命令自动分配最多 " + strconv.Itoa(maxSlots) + " 个窗口；窗口满时返回各窗口状态，用 read/kill 处理后重试。" +
				"本工具绝不中止运行中的命令：窗口里还有命令在跑时复用会被拒绝（提示正在运行及处理建议）。" +
				"窗口历史不被清空，可随时 read 回看。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host": map[string]any{
						"type":        "string",
						"description": "SSH 别名或主机名，需已在本机 ~/.ssh/config 中配置免密登录",
					},
					"command": map[string]any{
						"type":        "string",
						"description": "要执行的 shell 命令，可包含多行与任意引号",
					},
					"timeout_seconds": map[string]any{
						"type":        "integer",
						"description": "阻塞等待上限，超时后返回当前输出且命令继续运行。默认 120",
						"default":     120,
					},
				},
				"required": []string{"host", "command"},
			},
		},
		{
			"name":        "list",
			"description": "列出目标设备上的 tmux 会话，包含是否已结束、最后活动时间和当前命令。本进程的专属会话在其中以 ret- 开头。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host": map[string]any{"type": "string", "description": "SSH 别名"},
				},
				"required": []string{"host"},
			},
		},
		{
			"name":        "read",
			"description": "读取本进程专属 tmux 会话中某个窗口的最近输出，包含历史缓冲。不阻塞。默认读最近一次 exec 的窗口。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host": map[string]any{"type": "string", "description": "SSH 别名"},
					"window": map[string]any{
						"type":        "integer",
						"description": "窗口号 0-" + strconv.Itoa(maxSlots-1) + "，来自 exec 返回的 window 字段。省略时默认最近一次 exec 的窗口",
					},
					"lines": map[string]any{
						"type":        "integer",
						"description": "向上回溯的行数，默认 200",
						"default":     200,
					},
				},
				"required": []string{"host"},
			},
		},
		{
			"name":        "kill",
			"description": "结束本进程专属会话中的任务。传 window 结束单个窗口（0-" + strconv.Itoa(maxSlots-1) + "，默认最近一次 exec 的窗口）；省略 window 时删除整个会话（中止全部窗口任务）。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host": map[string]any{"type": "string", "description": "SSH 别名"},
					"window": map[string]any{
						"type":        "integer",
						"description": "窗口号 0-" + strconv.Itoa(maxSlots-1) + "，只结束该窗口。省略时删除整个会话（中止全部窗口任务）",
					},
				},
				"required": []string{"host"},
			},
		},
	}
}

func dispatchTool(ctx context.Context, name string, args json.RawMessage) (string, bool) {
	switch name {
	case "exec":
		return toolExec(ctx, args)
	case "list":
		return toolList(ctx, args)
	case "read":
		return toolRead(ctx, args)
	case "kill":
		return toolKill(ctx, args)
	default:
		return "unknown tool: " + name, true
	}
}

type execArgs struct {
	Host           string `json:"host"`
	Command        string `json:"command"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

type execReply struct {
	Mode      string `json:"mode"`
	Session   string `json:"session"`
	Window    *int   `json:"window"`
	ExitCode  *int   `json:"exit_code"`
	TimedOut  bool   `json:"timed_out"`
	Output    string `json:"output"`
	Truncated bool   `json:"truncated,omitempty"`
}

func noTmuxMessage(host string) string {
	return host + " 未安装 tmux，不支持会话操作。" +
		"exec 在该设备上会自动降级为直接 SSH 执行，但没有会话可列出、读取或结束。" +
		"如需会话能力，请在目标设备安装 tmux。"
}

func toJSON(v any) string {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf(`{"error":%q}`, err.Error())
	}
	return string(data)
}

func toolExec(ctx context.Context, raw json.RawMessage) (string, bool) {
	var args execArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	if err := validateHost(args.Host); err != nil {
		return err.Error(), true
	}
	if strings.TrimSpace(args.Command) == "" {
		return "command must not be empty", true
	}
	if args.TimeoutSeconds <= 0 {
		args.TimeoutSeconds = 120
	}
	if args.TimeoutSeconds > maxTimeoutSeconds {
		args.TimeoutSeconds = maxTimeoutSeconds
	}

	session := instanceSession
	slots := slotsFor(args.Host)
	// 持久 shell 模型下复用即由窗口内的 Ctrl+C 就绪流程中止旧命令。
	window, _ := slots.acquire()
	if window < 0 {
		return "并发已满（上限 " + strconv.Itoa(maxSlots) + "）。" + slots.busyReport() +
			"\n本工具不会中止运行中的命令；可先 read 读取窗口输出等待完成，或 kill 指定 window 结束单个任务后重试。", true
	}
	// Go 侧超时留出余量，让远端等待先返回结论。
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(args.TimeoutSeconds)*time.Second+20*time.Second)
	defer cancel()

	hasTmux, err := tmuxCap.Has(callCtx, args.Host)
	if err != nil {
		return err.Error(), true
	}
	if !hasTmux {
		// 直连模式不占窗口槽位，timeout_seconds 就是硬超时。
		slots.release(window, slotFree)
		directCtx, directCancel := context.WithTimeout(ctx, time.Duration(args.TimeoutSeconds)*time.Second)
		defer directCancel()
		return directExec(directCtx, args)
	}

	seq := newSentinelSeq()
	stdout, stderr, code, err := runSSH(callCtx, args.Host, execScript(session, window, seq, args.Command, args.TimeoutSeconds))
	if err != nil {
		slots.release(window, slotOrphan)
		return fmt.Sprintf("ssh to %s failed: %v", args.Host, err), true
	}
	if code != 0 {
		// 远端脚本失败早于任何命令启动，窗口无任务，释放为空闲。
		slots.release(window, slotFree)
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = strings.TrimSpace(stdout)
		}
		return fmt.Sprintf("remote script exited %d: %s", code, msg), true
	}

	resp, err := parseStartResult(session, stdout, seq)
	if err != nil {
		slots.release(window, slotOrphan)
		return err.Error(), true
	}

	if resp.Status == "2" {
		// tmux 基建错误：实例会话已被删除（人工清理或并发 kill），全部槽位复位。
		slots.sessionGone()
		reply := execReply{Mode: resp.Mode, Session: resp.Session}
		return toJSON(reply), false
	}
	if resp.Status == "4" {
		// 窗口忙（有命令在跑，复用被守卫拒绝）：槽位按 orphan 记录，返回指引。
		slots.release(window, slotOrphan)
		reply := execReply{Mode: resp.Mode, Session: resp.Session, Window: &window}
		return "窗口 " + strconv.Itoa(window) + " " + busyHint + "（正在运行: " + strings.TrimSpace(resp.ExitCode) + "）\n" + toJSON(reply), false
	}
	switch resp.Status {
	case "1":
		// 命令已结束，窗口回收为空闲。
		slots.release(window, slotFree)
	default:
		// 超时仍在运行：转 orphan，由下次满载回收。
		slots.release(window, slotOrphan)
	}

	w := window
	reply := execReply{
		Mode:      resp.Mode,
		Session:   resp.Session,
		Window:    &w,
		TimedOut:  !resp.Dead,
		Output:    paneResultText(resp.Output, seq, args.Command),
		Truncated: resp.Truncated,
	}
	if resp.Dead {
		if n, convErr := strconv.Atoi(resp.ExitCode); convErr == nil {
			reply.ExitCode = &n
		}
	}
	return toJSON(reply), false
}

// directExec 在目标设备没有 tmux 时降级为直接 SSH 执行。
// 命令经 stdin 交给远端 sh -s，不经命令行解析，也不需要 base64。
// 降级语义差异由 mode=direct 与 timed_out 表达，工具 description 已说明限制，不在返回值里附加提示文本。
func directExec(ctx context.Context, args execArgs) (string, bool) {
	stdout, stderr, code, err := runSSHStdin(ctx, args.Host, args.Command)

	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	if err != nil && !timedOut {
		return fmt.Sprintf("在 %s 上直接执行失败: %v", args.Host, err), true
	}

	combined := stdout
	if s := strings.TrimRight(stderr, "\n"); s != "" {
		if combined != "" && !strings.HasSuffix(combined, "\n") {
			combined += "\n"
		}
		combined += s
	}
	output, truncated := cleanOutput(combined)

	reply := execReply{
		Mode:      modeDirect,
		TimedOut:  timedOut,
		Output:    output,
		Truncated: truncated,
	}
	if !timedOut {
		n := code
		reply.ExitCode = &n
	}
	return toJSON(reply), false
}

func toolList(ctx context.Context, raw json.RawMessage) (string, bool) {
	var args struct {
		Host string `json:"host"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	if err := validateHost(args.Host); err != nil {
		return err.Error(), true
	}

	hasTmux, err := tmuxCap.Has(ctx, args.Host)
	if err != nil {
		return err.Error(), true
	}
	if !hasTmux {
		return noTmuxMessage(args.Host), true
	}

	stdout, stderr, code, err := runSSH(ctx, args.Host, listScript())
	if err != nil {
		return fmt.Sprintf("ssh to %s failed: %v", args.Host, err), true
	}
	if code != 0 {
		return strings.TrimSpace(stderr), true
	}

	sessions := parseSessionList(stdout)
	type item struct {
		Session  string `json:"session"`
		Dead     bool   `json:"dead"`
		Activity string `json:"activity"`
		IdleSecs int64  `json:"idle_seconds"`
		Command  string `json:"command"`
	}
	items := make([]item, 0, len(sessions))
	now := time.Now().Unix()
	for _, s := range sessions {
		idle := int64(0)
		if ts, convErr := strconv.ParseInt(s.Activity, 10, 64); convErr == nil {
			idle = now - ts
			if idle < 0 {
				idle = 0
			}
		}
		items = append(items, item{
			Session:  s.Name,
			Dead:     s.Dead,
			Activity: s.Activity,
			IdleSecs: idle,
			Command:  s.Command,
		})
	}
	return toJSON(map[string]any{"host": args.Host, "count": len(items), "sessions": items}), false
}

func toolRead(ctx context.Context, raw json.RawMessage) (string, bool) {
	var args struct {
		Host   string `json:"host"`
		Window *int   `json:"window"`
		Lines  int    `json:"lines"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	if err := validateHost(args.Host); err != nil {
		return err.Error(), true
	}
	window, err := resolveWindow(args.Host, args.Window)
	if err != nil {
		return err.Error(), true
	}
	if args.Lines <= 0 {
		args.Lines = 200
	}
	if args.Lines > 5000 {
		args.Lines = 5000
	}

	hasTmux, err := tmuxCap.Has(ctx, args.Host)
	if err != nil {
		return err.Error(), true
	}
	if !hasTmux {
		return noTmuxMessage(args.Host), true
	}

	stdout, stderr, code, err := runSSH(ctx, args.Host, readScript(instanceSession, window, args.Lines))
	if err != nil {
		return fmt.Sprintf("ssh to %s failed: %v", args.Host, err), true
	}
	if code != 0 {
		return strings.TrimSpace(stderr), true
	}
	output, truncated := cleanOutput(stdout)
	return toJSON(map[string]any{
		"host":      args.Host,
		"session":   instanceSession,
		"window":    window,
		"output":    output,
		"truncated": truncated,
	}), false
}

func toolKill(ctx context.Context, raw json.RawMessage) (string, bool) {
	var args struct {
		Host    string `json:"host"`
		Session string `json:"session"`
		Window  *int   `json:"window"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	if err := validateHost(args.Host); err != nil {
		return err.Error(), true
	}

	hasTmux, err := tmuxCap.Has(ctx, args.Host)
	if err != nil {
		return err.Error(), true
	}
	if !hasTmux {
		return noTmuxMessage(args.Host), true
	}

	// 显式给会话名是运维清理意图：删整个目标会话，忽略 window。
	// 目标默认是本进程的实例会话；省略 window 时删整个会话（含全部后台任务）。
	target := instanceSession
	window := -1
	if args.Session != "" {
		if err := validateSession(args.Session); err != nil {
			return err.Error(), true
		}
		target = args.Session
	} else if args.Window != nil {
		if *args.Window < 0 || *args.Window >= maxSlots {
			return "window 必须在 0 到 " + strconv.Itoa(maxSlots-1) + " 之间", true
		}
		window = *args.Window
	}

	if _, stderr, code, err := runSSH(ctx, args.Host, killScript(target, window)); err != nil {
		return fmt.Sprintf("ssh to %s failed: %v", args.Host, err), true
	} else if code != 0 {
		if code == 3 {
			return "会话 " + target + " 不归本工具管理（缺少归属标记），拒绝删除。", true
		}
		return strings.TrimSpace(stderr), true
	}
	if args.Session != "" {
		return toJSON(map[string]any{"host": args.Host, "session": target, "killed": true}), false
	}
	if window < 0 {
		// 删整会话：该主机全部槽位复位。
		slotsFor(args.Host).sessionGone()
		return toJSON(map[string]any{"host": args.Host, "session": target, "killed": true}), false
	}
	if target == instanceSession {
		slotsFor(args.Host).dropWindow(window)
	}
	return toJSON(map[string]any{"host": args.Host, "session": target, "window": window, "killed": true}), false
}

// resolveWindow 把可选的 window 参数解析为目标窗口。默认最近一次 exec 的窗口。
func resolveWindow(host string, p *int) (int, error) {
	if p == nil {
		return slotsFor(host).lastWindow()
	}
	if *p < 0 || *p >= maxSlots {
		return 0, fmt.Errorf("window 必须在 0 到 %d 之间", maxSlots-1)
	}
	return *p, nil
}
