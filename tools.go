package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const versionString = "0.1.0"

// maxTimeoutSeconds 限制单次阻塞等待上限，避免 Go 侧无限期挂住。
const maxTimeoutSeconds = 3600

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name": "remote_exec",
			"description": "在目标设备的 tmux 会话中执行一条命令，阻塞至结束或超时，返回退出码与终端输出。" +
				"命令通过 base64 传输，可安全携带引号、$ 和换行。" +
				"会话默认保留，用户可用 `tmux attach -r -t <session>` 旁观或回看。",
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
						"description": "结束后是否保留会话供观测，默认 true",
						"default":     true,
					},
				},
				"required": []string{"host", "command"},
			},
		},
		{
			"name":        "session_list",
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
			"name":        "session_read",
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
			"name":        "session_kill",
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
	case "remote_exec":
		return toolRemoteExec(ctx, args)
	case "session_list":
		return toolSessionList(ctx, args)
	case "session_read":
		return toolSessionRead(ctx, args)
	case "session_kill":
		return toolSessionKill(ctx, args)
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
	Session   string `json:"session"`
	ExitCode  *int   `json:"exit_code"`
	TimedOut  bool   `json:"timed_out"`
	Kept      bool   `json:"kept"`
	Output    string `json:"output"`
	Truncated bool   `json:"truncated,omitempty"`
	Note      string `json:"note,omitempty"`
}

func toJSON(v any) string {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf(`{"error":%q}`, err.Error())
	}
	return string(data)
}

func toolRemoteExec(ctx context.Context, raw json.RawMessage) (string, bool) {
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

	keep := true
	if args.Keep != nil {
		keep = *args.Keep
	}

	// Go 侧超时留出余量，让远端等待先返回结论。
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(args.TimeoutSeconds)*time.Second+20*time.Second)
	defer cancel()

	stdout, stderr, code, err := runSSH(callCtx, args.Host, startScript(session, args.Command, args.TimeoutSeconds))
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

	res, err := parseStartResult(session, stdout)
	if err != nil {
		return err.Error(), true
	}

	reply := execReply{
		Session:   res.Session,
		TimedOut:  !res.Dead,
		Kept:      keep,
		Output:    res.Output,
		Truncated: res.Truncated,
	}
	if res.Dead {
		if n, convErr := strconv.Atoi(res.ExitCode); convErr == nil {
			reply.ExitCode = &n
		}
	} else {
		reply.Note = "命令仍在运行，输出为当前快照。可继续用 session_read 查看，或用 session_kill 中止。"
	}

	if !keep {
		if _, _, _, killErr := runSSH(ctx, args.Host, killScript(session)); killErr != nil {
			reply.Note = strings.TrimSpace(reply.Note + " 清理会话失败: " + killErr.Error())
		}
	}
	return toJSON(reply), false
}

func toolSessionList(ctx context.Context, raw json.RawMessage) (string, bool) {
	var args struct {
		Host string `json:"host"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	if err := validateHost(args.Host); err != nil {
		return err.Error(), true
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

func toolSessionRead(ctx context.Context, raw json.RawMessage) (string, bool) {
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

func toolSessionKill(ctx context.Context, raw json.RawMessage) (string, bool) {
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

	if _, stderr, code, err := runSSH(ctx, args.Host, killScript(args.Session)); err != nil {
		return fmt.Sprintf("ssh to %s failed: %v", args.Host, err), true
	} else if code != 0 {
		return strings.TrimSpace(stderr), true
	}
	return toJSON(map[string]any{"host": args.Host, "session": args.Session, "killed": true}), false
}
