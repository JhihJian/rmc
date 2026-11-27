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

const versionString = "0.1.0"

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
				"自动命名的会话结束即清理；显式传 session 名则复用同一窗口反复执行，会话保留供人 attach 旁观和 read 回看，用完用 kill 删除。" +
				"复用同名会话会中止上一条还在跑的命令，重入不会残留旧输出。用户自建的会话会被拒绝复用或删除。",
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
						"description": "阻塞等待上限，超时后返回当前输出且会话继续运行。默认 120",
						"default":     120,
					},
					"session": map[string]any{
						"type":        "string",
						"description": "会话名，仅限字母数字下划线和短横线。省略时自动生成 ret- 前缀名",
					},
					"keep": map[string]any{
						"type":        "boolean",
						"description": "结束后是否保留会话供观测，默认 false，即结束即清理。仍运行的命令不受影响，会话一律保留",
						"default":     false,
					},
				},
				"required": []string{"host", "command"},
			},
		},
		{
			"name":        "list",
			"description": "列出目标设备上由本工具创建的 tmux 会话，包含是否已结束、最后活动时间和当前命令。",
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
			"description": "读取目标设备上某个会话的最近输出，包含历史缓冲。不阻塞。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host":    map[string]any{"type": "string", "description": "SSH 别名"},
					"session": map[string]any{"type": "string", "description": "会话名"},
					"lines": map[string]any{
						"type":        "integer",
						"description": "向上回溯的行数，默认 200",
						"default":     200,
					},
				},
				"required": []string{"host", "session"},
			},
		},
		{
			"name":        "kill",
			"description": "结束并删除目标设备上的会话。用于清理已结束会话或中止仍在运行的任务。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host":    map[string]any{"type": "string", "description": "SSH 别名"},
					"session": map[string]any{"type": "string", "description": "会话名"},
				},
				"required": []string{"host", "session"},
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
	Session        string `json:"session"`
	Keep           *bool  `json:"keep"`
}

type execReply struct {
	Mode      string `json:"mode"`
	Session   string `json:"session,omitempty"`
	ExitCode  *int   `json:"exit_code"`
	TimedOut  bool   `json:"timed_out"`
	Kept      bool   `json:"kept"`
	Output    string `json:"output"`
	Truncated bool   `json:"truncated,omitempty"`
	Note      string `json:"note,omitempty"`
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

	session := args.Session
	if session == "" {
		session = newSessionName()
	} else {
		if err := validateSession(session); err != nil {
			return err.Error(), true
		}
	}

	keep := false
	if args.Keep != nil {
		keep = *args.Keep
	}
	// 显式命名 = 声明持久意图，会话保留供人旁观和回看；显式 keep=false 压过这个默认，
	// 用于「固定窗口跑完即清」的一次性场景。
	named := args.Session != ""
	if named && args.Keep == nil {
		keep = true
	}

	// Go 侧超时留出余量，让远端等待先返回结论。
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(args.TimeoutSeconds)*time.Second+20*time.Second)
	defer cancel()

	hasTmux, err := tmuxCap.Has(callCtx, args.Host)
	if err != nil {
		return err.Error(), true
	}
	if !hasTmux {
		// 直连模式没有「远端继续运行」这回事，timeout_seconds 就是硬超时。
		directCtx, directCancel := context.WithTimeout(ctx, time.Duration(args.TimeoutSeconds)*time.Second)
		defer directCancel()
		return directExec(directCtx, args)
	}

	stdout, stderr, code, err := runSSH(callCtx, args.Host, startScript(session, args.Command, args.TimeoutSeconds, keep))
	if err != nil {
		return fmt.Sprintf("ssh to %s failed: %v", args.Host, err), true
	}
	if code != 0 {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = strings.TrimSpace(stdout)
		}
		return fmt.Sprintf("remote script exited %d: %s", code, msg), true
	}

	res, err := parseStartResult(session, stdout, keep)
	if err != nil {
		return err.Error(), true
	}

	reply := execReply{
		Mode:      res.Mode,
		Session:   res.Session,
		TimedOut:  !res.Dead,
		Kept:      res.Kept,
		Output:    res.Output,
		Truncated: res.Truncated,
	}
	if res.Dead {
		if n, convErr := strconv.Atoi(res.ExitCode); convErr == nil {
			reply.ExitCode = &n
		}
		if !res.Kept {
			reply.Note = "命令已结束，会话已清理。"
		} else if named {
			reply.Note = "命令已结束，命名会话已保留。可传同名 session 复用同一窗口，用完后用 kill 删除。"
		}
	} else {
		reply.Note = "命令仍在运行，会话已保留，输出为当前快照。可继续用 read 查看，或用 kill 中止。"
	}
	return toJSON(reply), false
}

// directExec 在目标设备没有 tmux 时降级为直接 SSH 执行。
// 命令经 stdin 交给远端 sh -s，不经命令行解析，也不需要 base64。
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
		Kept:      false,
		TimedOut:  timedOut,
		Output:    output,
		Truncated: truncated,
		Note: "该设备未安装 tmux，已降级为直接 SSH 执行" +
			"：不保留会话，人无法旁观，结束后也不能用 read 回看。" +
			"timeout_seconds 在这里是硬超时，超时后本地 ssh 会被终止，远端命令可能随之中断。",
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
		Host    string `json:"host"`
		Session string `json:"session"`
		Lines   int    `json:"lines"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	if err := validateHost(args.Host); err != nil {
		return err.Error(), true
	}
	if err := validateSession(args.Session); err != nil {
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

	stdout, stderr, code, err := runSSH(ctx, args.Host, readScript(args.Session, args.Lines))
	if err != nil {
		return fmt.Sprintf("ssh to %s failed: %v", args.Host, err), true
	}
	if code != 0 {
		return strings.TrimSpace(stderr), true
	}
	output, truncated := cleanOutput(stdout)
	return toJSON(map[string]any{
		"host":      args.Host,
		"session":   args.Session,
		"output":    output,
		"truncated": truncated,
	}), false
}

func toolKill(ctx context.Context, raw json.RawMessage) (string, bool) {
	var args struct {
		Host    string `json:"host"`
		Session string `json:"session"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	if err := validateHost(args.Host); err != nil {
		return err.Error(), true
	}
	if err := validateSession(args.Session); err != nil {
		return err.Error(), true
	}

	hasTmux, err := tmuxCap.Has(ctx, args.Host)
	if err != nil {
		return err.Error(), true
	}
	if !hasTmux {
		return noTmuxMessage(args.Host), true
	}

	if _, stderr, code, err := runSSH(ctx, args.Host, killScript(args.Session)); err != nil {
		return fmt.Sprintf("ssh to %s failed: %v", args.Host, err), true
	} else if code != 0 {
		if code == 3 {
			return fmt.Sprintf("会话 %s 不归本工具管理（缺少归属标记），拒绝删除。", args.Session), true
		}
		return strings.TrimSpace(stderr), true
	}
	return toJSON(map[string]any{"host": args.Host, "session": args.Session, "killed": true}), false
}
