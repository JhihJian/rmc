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
	"time"
)

// busyHint 是 status 4（窗口忙）的统一指引文本。
const busyHint = "该窗口有命令正在运行，本工具不中止运行中的命令。可 read 等待其完成，或 kill 结束后重试，或改用其它空闲窗口。"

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

	// beginMarker/doneMarker 是键入窗口的完成哨兵前缀，写入时拼接当次序号：
	// __RET_BEGIN_<seq>__ / __RET_DONE_<seq>__ <exit>。带序号后旧命令的哨兵
	// 不再参与锚定，输出超限挤进旧历史时也能准确截取本次区间。
	beginMarker = "__RET_BEGIN_"
	doneMarker  = "__RET_DONE_"

	// readyTicks 是新建/重建窗口后等待 bash 就绪的总轮数上限。
	readyTicks = 15
	// historyLimit 是本工具窗口的回滚行数，保证长输出可回看、可截取。
	historyLimit = "5000"
)

var (
	hostPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,252}$`)
	sessionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	// 旧版 tmux 在 remain-on-exit 时插入的提示行，不属于命令输出。
	deadBannerPattern = regexp.MustCompile(`^Pane is dead \(`)
	// 完成哨兵行：行首锚定 + 当次序号 + 数字退出码。键入回显带提示符前缀且 $? 未展开，不会命中。
	doneLinePattern   = `^__RET_DONE_([0-9a-z]+)__ ([0-9]{1,3})$`
	doneLinePatternRe = regexp.MustCompile(doneLinePattern)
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
	Seq       string
}

// newSentinelSeq 生成当次执行的哨兵序号（纳秒时间 base36，同一窗口碰撞概率可忽略）。
func newSentinelSeq() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36)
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

// execScript 构造一次完整执行：确认归属与持久 shell 窗口、把命令逐行键入、
// 远端轮询完成哨兵、返回本条命令的窗口缓冲切片。
//
// seq 由调用方生成并传入：哨兵序号必须与解析端（parseStartResult/paneResultText）
// 用的是同一个，否则哨兵永远锚定不到，输出退化为原始缓冲。此前 seq 在此函数内部
// 单独生成、调用方又生成一份，两端对不上，正是 e2e 输出未净化的根因。
//
// 执行模型：窗口跑持久交互 bash，命令经 base64 传输后由 tmux send-keys 逐行键入，
// 窗口里呈现明文命令与真实回显，输出在缓冲里追加，历史不丢。
// 本工具从不替 agent 中止窗口里还在跑的命令：窗口不空闲时返回 status 4 由调用方决定。
// 状态码：1=完成（含退出码），0=超时仍在跑，2=tmux 基建错误，3=会话不归本工具，4=窗口忙（命令未结束，复用被拒绝）。
func execScript(session string, window int, seq, command string, timeoutSeconds int) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(command))
	ticks := timeoutSeconds * 5 // 每 0.2 秒一轮
	if ticks < 1 {
		ticks = 1
	}
	target := fmt.Sprintf("%s:%d", session, window)
	// 哨兵带当次序号：旧命令的哨兵变成死数据，不参与本次锚定。
	beginLine := beginMarker + seq + "__"
	doneLine := doneMarker + seq + "__"

	var b strings.Builder
	// 状态输出统一走 emit，保证解析端只见一条状态行。
	b.WriteString("emit() { echo '" + statusMarker + " '\"$1 $2\"; }\n")

	// 归属探测：1=本工具的会话可复用，0=存在但不属于本工具，空=不存在需新建。
	// 会话名不含空白与竖线，字段拆分安全。不用 tmux -t 探测，避开前缀误命中。
	// 用户选项在 tmux 格式串里必须写成 #{@rmc}，不带花括号是字面文本。
	probe := "tmux list-sessions -F '#S|#{" + managedOption + "}' 2>/dev/null | awk -F\"|\" -v n='" + session + "' '$1==n{print $2+0; exit}'"
	b.WriteString("info=$(" + probe + ")\n")
	b.WriteString("if [ \"$info\" = \"0\" ]; then emit 3 -; exit 0; fi\n")
	b.WriteString("if [ -z \"$info\" ]; then tmux new-session -d -s '" + session + "' -n init || true; fi\n")
	// 窗口可能被人工删掉（索引出现空洞），缺失则重建；两种情况都要重新设选项。
	b.WriteString("if ! tmux list-windows -t '" + session + "' -F '#I' 2>/dev/null | grep -qx '" + strconv.Itoa(window) + "'; then\n")
	// 基建失败（如会话刚被并发 kill 删除）统一走 status 2，让 Go 侧复位槽位。
	b.WriteString("  tmux new-window -d -t '" + target + "' -n task 'bash -i' || { emit 2 -; exit 0; }\n")
	b.WriteString("fi\n")
	// remain-on-exit、history-limit 只设在本会话，归属标记同样只设在本会话，不碰目标机全局配置。
	// 实测（tmux 3.4）：history-limit 只在 pane 创建时刻生效——新窗口的 pane 从会话作用域继承，
	// respawn-pane 沿用窗口原值，事后 set-window-option 无效。所以设会话作用域，窗口在建之后
	// 创建即继承；remain-on-exit 再补一份 window 级保险，兼顾设置之前已存在的窗口。
	b.WriteString("tmux set-option -t '" + session + "' history-limit " + historyLimit + "\n")
	b.WriteString("tmux set-option -t '" + session + "' remain-on-exit on\n")
	b.WriteString("tmux set-window-option -t '" + target + "' remain-on-exit on\n")
	b.WriteString("tmux set-option -t '" + session + "' " + managedOption + " 1\n")

	// 窗口状态守卫：只有前台已是持久 bash（空闲）才键入新命令。
	// 前台非 bash 表示有命令在跑：拒绝键入并报 status 4（附前台命令名），
	// 不发 Ctrl+C，不替换 pane。pane 死亡（旧实现遗留、重启孤儿）时重建并等 bash 就绪。
	b.WriteString("n=0\n")
	b.WriteString("while : ; do\n")
	b.WriteString("  st=$(tmux display -p -t '" + target + "' '#{pane_dead} #{pane_current_command}' 2>/dev/null) || { emit 2 -; exit 0; }\n")
	b.WriteString("  set -- $st\n")
	b.WriteString("  if [ \"${2:-}\" = \"bash\" ]; then break; fi\n")
	b.WriteString("  if [ \"${1:-}\" = \"1\" ] && [ \"$n\" = \"0\" ]; then\n")
	b.WriteString("    tmux respawn-pane -k -t '" + target + "' 'bash -i' || { emit 2 -; exit 0; }\n")
	b.WriteString("  fi\n")
	b.WriteString("  n=$((n+1))\n")
	b.WriteString("  if [ \"$n\" -ge " + strconv.Itoa(readyTicks) + " ]; then emit 4 \"${2:-unknown}\"; exit 0; fi\n")
	b.WriteString("  sleep " + pollInterval + "\n")
	b.WriteString("done\n")

	// 记录缓冲基线：之后只读本次新增内容，重启或复用窗口后旧哨兵不会误判。
	// capture-pane 的 -S 是「可见区顶部往下第 N 行」的相对位移，不是历史下标。
	// 绝对锚点 = 当时(history+pane_height) - 当前(history)。若直接拿当时的
	// history_size 当正数 -S，取景窗会随历史增长而滑动，导致切片漏行、
	// 误撞旧哨兵或永远看不到新哨兵。
	b.WriteString("base=$(tmux display -p -t '" + target + "' '#{history_size} #{pane_height}')\n")
	b.WriteString("case \"$base\" in ''|*[!0-9]*) base='0 0' ;; esac\n")
	b.WriteString("hs=$(( ${base% *} + ${base#* } ))\n")

	// 键入起始哨兵，随后逐行键入命令。命令体经 base64 传输，解码到变量后
	// 由 send-keys 逐行投递：窗口里是明文命令与真实回显，换行由 Enter 执行。
	b.WriteString("tmux send-keys -t '" + target + "' -l 'echo " + beginLine + "'\n")
	b.WriteString("tmux send-keys -t '" + target + "' Enter\n")
	b.WriteString("sleep 0.05\n")
	b.WriteString("payload=$(echo " + encoded + "|base64 -d)\n")
	b.WriteString("printf '%s\\n' \"$payload\" | while IFS= read -r line; do\n")
	b.WriteString("  tmux send-keys -t '" + target + "' -l \"$line\"\n")
	b.WriteString("  tmux send-keys -t '" + target + "' Enter\n")
	b.WriteString("  sleep 0.03\n")
	b.WriteString("done\n")
	// 结束哨兵：执行时展开为「哨兵 退出码」，是缓冲里唯一能命中锚定形状的行。
	b.WriteString("tmux send-keys -t '" + target + "' -l 'echo " + doneLine + " $?'\n")
	b.WriteString("tmux send-keys -t '" + target + "' Enter\n")

	// 远端轮询完成哨兵，只在基线之后的新增缓冲里找，等待不出 SSH 往返。
	b.WriteString("ticks=" + strconv.Itoa(ticks) + "\nn=0\ncode=\n")
	b.WriteString("while : ; do\n")
	b.WriteString("  off=$(( hs - $(tmux display -p -t '" + target + "' '#{history_size}') ))\n")
	b.WriteString("  [ \"$off\" -lt 0 ] && off=0\n")
	b.WriteString(`  pane=$(tmux capture-pane -p -S $off -t '` + target + `' 2>/dev/null) || { emit 2 -; break; }
`)
	b.WriteString(`  code=$(printf '%s\n' "$pane" | sed -n 's/^` + doneLine + ` \([0-9][0-9]*\)$/\1/p' | tail -1)
`)
	b.WriteString("  if [ -n \"$code\" ]; then emit 1 \"$code\"; break; fi\n")
	b.WriteString("  n=$((n+1))\n")
	b.WriteString("  if [ \"$n\" -ge \"$ticks\" ]; then emit 0 -; break; fi\n")
	b.WriteString("  sleep " + pollInterval + "\n")
	b.WriteString("done\n")
	b.WriteString("echo \"" + outputMarker + "\"\n")
	b.WriteString("off=$(( hs - $(tmux display -p -t '" + target + "' '#{history_size}') ))\n")
	b.WriteString("[ \"$off\" -lt 0 ] && off=0\n")
	b.WriteString("tmux capture-pane -p -S $off -t '" + target + "' 2>/dev/null\n")
	// 结论全部由状态行携带，最后一条命令的退出码不得泄漏为脚本退出码。
	b.WriteString("exit 0\n")
	return b.String()
}

// parseStartResult 解析 execScript 的输出。seq 是当次哨兵序号，用于提取本条
// 命令的输出区间。状态 3 表示目标会话存在但不归本工具管理，拒绝复用。
func parseStartResult(session, raw, seq string) (sessionResult, error) {
	res := sessionResult{Mode: modeTmux, Session: session, Seq: seq}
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

// extractPaneResult 从窗口缓冲切片里截取本条命令的结果，并净化为纯输出：
//   - 取当次序号的起始哨兵之后、结束哨兵之前的行；旧序号哨兵不会命中，
//     输出超限挤进旧历史也能准确截取。
//   - 剥掉含 __RET_ 的哨兵行，以及以任一命令行结尾的键入回显行（带提示符
//     或裸键入残影均命中）；窗口显示不变，仅净化返回给调用方的文本。
//
// found=false 表示没找到完整哨兵对（超时、被人工干预），调用方应回退到原始缓冲。
func extractPaneResult(raw, seq, command string) (string, bool) {
	beginLine := beginMarker + seq + "__"
	doneRe := regexp.MustCompile(`^` + regexp.QuoteMeta(doneMarker+seq+"__") + ` ([0-9]{1,3})$`)
	cmdLines := strings.Split(command, "\n")
	lines := strings.Split(raw, "\n")
	begin, done := -1, -1
	for i, line := range lines {
		t := strings.TrimRight(line, " \t\r")
		if t == beginLine {
			begin = i
			continue
		}
		if doneRe.MatchString(t) {
			done = i
		}
	}
	if begin < 0 || done <= begin {
		return raw, false
	}
	kept := make([]string, 0, done-begin)
	for _, line := range lines[begin+1 : done] {
		t := strings.TrimRight(line, " \t\r")
		if strings.Contains(t, "__RET_") {
			continue
		}
		tt := strings.TrimSpace(t)
		echo := false
		for _, cl := range cmdLines {
			if cl != "" && strings.HasSuffix(tt, cl) {
				echo = true
				break
			}
		}
		if echo {
			continue
		}
		kept = append(kept, t)
	}
	return strings.Join(kept, "\n"), true
}

// paneResultText 是 extractPaneResult 的单值形式：找不到哨兵对时原样返回缓冲。
func paneResultText(raw, seq, command string) string {
	text, _ := extractPaneResult(raw, seq, command)
	return text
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
