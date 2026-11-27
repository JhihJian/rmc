package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

const (
	statusMarker = "__RET_STATUS__"
	outputMarker = "__RET_OUTPUT__"

	sessionPrefix = "ret-"

	// managedOption 是本工具打在自建会话上的 tmux 用户选项名，值为 1。
	// 用选项而不是会话名前缀判断归属，用户自定义会话名也能被 list 看到。
	managedOption = "@rmc"

	// 执行模式。tmux 模式提供会话存活与可观测性；direct 模式在目标设备无 tmux 时使用。
	modeTmux   = "tmux"
	modeDirect = "direct"

	// 轮询间隔与上限。远端等待，避免每条命令多次 SSH 往返。
	pollInterval = "0.2"
	maxOutput    = 96 * 1024
)

var (
	hostPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,252}$`)
	sessionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	// 旧版 tmux 在 remain-on-exit 时插入的提示行，不属于命令输出。
	deadBannerPattern = regexp.MustCompile(`^Pane is dead \(`)
)

// sessionResult 是远端一次调用返回的解析结果。
type sessionResult struct {
	Mode      string
	Session   string
	Status    string
	Dead      bool
	ExitCode  string
	Output    string
	Truncated bool
}

func validateHost(host string) error {
	if !hostPattern.MatchString(host) {
		return fmt.Errorf("invalid host %q: only letters, digits, dot, dash and underscore are allowed", host)
	}
	return nil
}

func validateSession(name string) error {
	if !sessionPattern.MatchString(name) {
		return fmt.Errorf("invalid session %q: only letters, digits, dash and underscore are allowed", name)
	}
	return nil
}

// runSSH 在目标机执行一段 shell 脚本。脚本经 stdin 交给远端 sh -s，
// 不经过任何命令行解析：管道、引号、$、换行都按字面生效。
func runSSH(ctx context.Context, host, script string) (stdout, stderr string, code int, err error) {
	return runSSHStdin(ctx, host, script)
}

// runSSHStdin 把脚本从标准输入交给远端的 sh -s 执行。
func runSSHStdin(ctx context.Context, host, script string) (stdout, stderr string, code int, err error) {
	cmd := exec.CommandContext(ctx, "ssh",
		"-q",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-T",
		host, "sh -s",
	)
	cmd.Stdin = strings.NewReader(script)

	var out, errOut strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errOut

	runErr := cmd.Run()
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return out.String(), errOut.String(), exitErr.ExitCode(), nil
		}
		if ctx.Err() != nil {
			return out.String(), errOut.String(), -1, ctx.Err()
		}
		return out.String(), errOut.String(), -1, runErr
	}
	return out.String(), errOut.String(), 0, nil
}

// DetectTmuxScript 用于判断目标设备是否装了 tmux。
func DetectTmuxScript() string {
	return "command -v tmux >/dev/null 2>&1 && echo yes || echo no\n"
}

// startScript 构造「探测归属 + 创建或复用窗口 + 设 remain-on-exit + 标记归属 + 用 base64 命令替换 pane」的脚本。
// 命令内容经 base64 传输，同时穿过 SSH 与 tmux 两层 shell 而不需要转义。
// remain-on-exit 只设在本会话窗口上，归属标记只设在本会话上，都不碰目标机的全局配置。
// reclaim 为 true 表示窗口里可能有上一条命令仍在跑（orphan），复用即声明放弃它。
// 窗口可能被人工 kill-window 删掉（索引出现空洞），此时重建并重新设选项。
// 窗口与命令的生命周期由 Go 侧槽位状态管理：已结束窗口的删除由 kill 显式完成或复用时清空。
func startScript(session string, window int, command string, timeoutSeconds int) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(command))
	ticks := timeoutSeconds * 5 // 每 0.2 秒一轮
	if ticks < 1 {
		ticks = 1
	}
	target := fmt.Sprintf("%s:%d", session, window)

	var b strings.Builder
	// 归属探测：1=本工具的会话可复用，0=存在但不属于本工具，空=不存在需新建。
	// 会话名不含空白与竖线，字段拆分安全。不用 tmux -t 探测，避开前缀误命中。
	// 用户选项在 tmux 格式串里必须写成 #{@rmc}，不带花括号是字面文本。
	probe := "tmux list-sessions -F '#S|#{" + managedOption + "}' 2>/dev/null | awk -F\"|\" -v n='" + session + "' '$1==n{print $2+0; exit}'"
	b.WriteString("info=$(" + probe + ")\n")
	b.WriteString("if [ \"$info\" = \"0\" ]; then echo \"" + statusMarker + " 3 -\"; exit 0; fi\n")
	b.WriteString("if [ -z \"$info\" ]; then tmux new-session -d -s '" + session + "' -n init || true; fi\n")
	// 窗口可能被人工删掉（索引出现空洞），缺失则重建；两种情况都要重新设 remain-on-exit。
	b.WriteString("if ! tmux list-windows -t '" + session + "' -F '#I' 2>/dev/null | grep -qx '" + strconv.Itoa(window) + "'; then\n")
	// 基建失败（如会话刚被并发 kill 删除）统一走 status 2，让 Go 侧复位槽位。
	b.WriteString("  tmux new-window -d -t '" + target + "' -n task || { echo '" + statusMarker + " 2 -'; exit 0; }\n")
	b.WriteString("fi\n")
	b.WriteString("tmux set-window-option -t '" + target + "' remain-on-exit on\n")
	b.WriteString("tmux set-option -t '" + session + "' " + managedOption + " 1\n")
	// respawn 偶发失败（pane 尚未就绪或已被回收）时重建窗口兜底，new-window 返回的 pane 必然存在。
	b.WriteString("tmux respawn-pane -k -t '" + target + "' -- sh -c 'echo " + encoded + "|base64 -d|sh' || {\n")
	b.WriteString("  tmux new-window -d -t '" + target + "' -n task || { echo '" + statusMarker + " 2 -'; exit 0; }\n")
	b.WriteString("  tmux set-window-option -t '" + target + "' remain-on-exit on\n")
	b.WriteString("  tmux respawn-pane -k -t '" + target + "' -- sh -c 'echo " + encoded + "|base64 -d|sh'\n")
	b.WriteString("}\n")
	b.WriteString("n=0\ndead=0\n")
	b.WriteString("while : ; do\n")
	b.WriteString("  st=$(tmux display -p -t '" + target + "' '#{pane_dead} #{pane_dead_status}' 2>/dev/null) || { echo \"" + statusMarker + " 2 -\"; break; }\n")
	b.WriteString("  set -- $st\n")
	b.WriteString("  if [ \"${1:-}\" = \"1\" ]; then echo \"" + statusMarker + " 1 ${2:--}\"; dead=1; break; fi\n")
	b.WriteString("  n=$((n+1))\n")
	b.WriteString("  if [ \"$n\" -ge " + strconv.Itoa(ticks) + " ]; then echo \"" + statusMarker + " 0 -\"; break; fi\n")
	b.WriteString("  sleep " + pollInterval + "\n")
	b.WriteString("done\n")
	b.WriteString("echo \"" + outputMarker + "\"\n")
	b.WriteString("tmux capture-pane -p -S - -t '" + target + "' 2>/dev/null\n")
	// 结论全部由状态行携带，最后一条命令的退出码不得泄漏为脚本退出码。
	b.WriteString("exit 0\n")
	return b.String()
}

// parseStartResult 解析 startScript 的输出。
// 状态 3 表示目标会话存在但不归本工具管理，拒绝复用。
func parseStartResult(session, raw string) (sessionResult, error) {
	res := sessionResult{Mode: modeTmux, Session: session}
	statusLine := ""
	afterOutput := false
	var body []string

	for _, line := range strings.Split(raw, "\n") {
		if !afterOutput {
			if strings.HasPrefix(line, statusMarker) {
				statusLine = strings.TrimSpace(strings.TrimPrefix(line, statusMarker))
				continue
			}
			if line == outputMarker {
				afterOutput = true
				continue
			}
			continue
		}
		body = append(body, line)
	}

	if statusLine == "" {
		return res, fmt.Errorf("session %s: gateway did not report status", session)
	}
	fields := strings.Fields(statusLine)
	if len(fields) < 1 {
		return res, fmt.Errorf("session %s: malformed status %q", session, statusLine)
	}
	res.Status = fields[0]
	if fields[0] == "3" {
		return res, fmt.Errorf("session %s: 已存在但缺少本工具的归属标记，疑似用户自建会话，拒绝复用或中止", session)
	}
	res.Dead = fields[0] == "1"
	if len(fields) > 1 {
		res.ExitCode = fields[1]
	}
	res.Output, res.Truncated = cleanOutput(strings.Join(body, "\n"))
	return res, nil
}

// cleanOutput 去掉 tmux 的退出提示行、行尾空白和尾部空行，并在超长时截断。
func cleanOutput(raw string) (string, bool) {
	lines := strings.Split(raw, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if deadBannerPattern.MatchString(strings.TrimSpace(line)) {
			continue
		}
		kept = append(kept, strings.TrimRight(line, " \t"))
	}
	for len(kept) > 0 && kept[len(kept)-1] == "" {
		kept = kept[:len(kept)-1]
	}
	out := strings.Join(kept, "\n")
	if len(out) > maxOutput {
		return out[:maxOutput] + "\n\n[output truncated at 96 KiB]", true
	}
	return out, false
}

// listScript 列出本工具创建的会话。归属用会话选项判断，与会话名无关。
func listScript() string {
	return "tmux list-sessions -F '#{session_name}\t#{pane_dead}\t#{session_activity}\t#{pane_current_command}\t#{" +
		managedOption + "}' 2>/dev/null || true\n"
}

type sessionInfo struct {
	Name     string
	Dead     bool
	Activity string
	Command  string
}

func parseSessionList(raw string) []sessionInfo {
	var out []sessionInfo
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 5 {
			continue
		}
		// 未带归属标记的会话不属于本工具，跳过。
		if fields[4] != "1" {
			continue
		}
		out = append(out, sessionInfo{
			Name:     fields[0],
			Dead:     fields[1] == "1",
			Activity: fields[2],
			Command:  fields[3],
		})
	}
	return out
}

// readScript 读取窗口最近的若干行（含历史）。窗口缺失时返回可识别的空结果。
func readScript(session string, window int, lines int) string {
	if lines <= 0 {
		lines = 200
	}
	target := fmt.Sprintf("%s:%d", session, window)
	return "tmux list-windows -t '" + session + "' -F '#I' 2>/dev/null | grep -qx '" + strconv.Itoa(window) + "' || { echo \"window \"" + strconv.Itoa(window) + "\" 不存在，可能已被复用清空或人工删除\"; exit 0; }\n" +
		"tmux capture-pane -p -S -" + strconv.Itoa(lines) + " -t '" + target + "' 2>/dev/null || true\n"
}

// killScript 删除本工具的会话或单个窗口，保护用户自建会话。
// 状态码 3 表示目标不属于本工具。
func killScript(session string, window int) string {
	var b strings.Builder
	probe := "tmux list-sessions -F '#S|#{" + managedOption + "}' 2>/dev/null | awk -F\"|\" -v n='" + session + "' '$1==n{print $2+0; exit}'"
	b.WriteString("info=$(" + probe + ")\n")
	// 只拒绝「存在但无标记」；会话不存在说明已干净（如与本进程首个 exec 并发时），幂等成功。
	b.WriteString("if [ \"$info\" = \"0\" ]; then echo \"会话 " + session + " 不归本工具管理（缺少归属标记），拒绝删除。\" >&2; exit 3; fi\n")
	b.WriteString("if [ -z \"$info\" ]; then exit 0; fi\n")
	if window < 0 {
		b.WriteString("tmux kill-session -t '" + session + "' 2>/dev/null || true\n")
	} else {
		b.WriteString("tmux kill-window -t '" + session + ":" + strconv.Itoa(window) + "' 2>/dev/null || true\n")
	}
	return b.String()
}
