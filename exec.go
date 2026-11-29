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

	// 输出上限 96 KiB。
	maxOutput = 96 * 1024

	// readyTicks 是新建/重建窗口后等待 runner 就绪的轮数上限（每轮 0.04 秒）。
	readyTicks = 25
	// historyLimit 是本工具窗口的回滚行数，保证人工 attach 旁观可回看。
	historyLimit = "5000"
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
	Seq       string
}

// newSentinelSeq 生成当次执行的任务序号（纳秒时间 base36，同一窗口碰撞概率可忽略）。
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

// runnerScriptContent 是驻留在 tmux 窗口前景 PTY 里的轻量 POSIX sh 执行循环。
// 它从队列接单、在窗口打印明文命令、用 mkfifo + tee -i 将 stdout/stderr 同步写到
// 窗口屏幕与独立 out.<seq>.log，并在完成后写 rc.<seq> 且通过 tmux wait-for -U 唤醒调用方。
const runnerScriptContent = `#!/bin/sh
wdir="$1"
session="$2"
window="$3"
mkdir -p "$wdir"
rm -f "$wdir/busy" "$wdir/active"
echo "$$" > "$wdir/runner.pid"
: > "$wdir/ready"

exec_sh="sh"
if command -v bash >/dev/null 2>&1; then
  exec_sh="bash"
fi

wake_chan="rmc_wake_${session}_${window}"
lock=""
trap 'true' INT
trap '[ -n "${lock:-}" ] && tmux wait-for -U "$lock" 2>/dev/null || true; rm -f "$wdir/busy" "$wdir/runner.pid"; exit 0' HUP TERM

while : ; do
  if [ ! -f "$wdir/pending" ]; then
    tmux wait-for "$wake_chan" 2>/dev/null || sleep 0.2
    continue
  fi

  mv "$wdir/pending" "$wdir/active" 2>/dev/null || continue
  seq=$(cat "$wdir/active" 2>/dev/null)
  rm -f "$wdir/active"
  [ -z "$seq" ] && continue

  for f in "$wdir"/job.*.sh "$wdir"/out.*.log "$wdir"/rc.* "$wdir"/pipe.*; do
    [ -e "$f" ] || continue
    case "$f" in
      *"$seq"*) ;;
      *) rm -f "$f" ;;
    esac
  done

  job="$wdir/job.$seq.sh"
  out="$wdir/out.$seq.log"
  rcfile="$wdir/rc.$seq"
  pipe="$wdir/pipe.$seq"
  lock="rmc_lock_${session}_${window}_${seq}"

  rm -f "$out" "$rcfile" "$pipe"

  summary=$(awk 'NF{print; exit}' "$job" 2>/dev/null | cut -c1-80)
  [ -z "$summary" ] && summary="command"
  printf '%s\n' "$summary" > "$wdir/busy"
  printf '%s\n' "$seq" > "$wdir/last_seq"

  printf '\n\033[36m[rmc %s]\033[0m\n' "$seq"
  cat "$job"
  printf '\033[90m--- output ---\033[0m\n'

  mkfifo "$pipe"
  tee -i "$out" < "$pipe" &
  tee_pid=$!

  "$exec_sh" "$job" > "$pipe" 2>&1
  rc=$?

  wait "$tee_pid" 2>/dev/null || true
  rm -f "$pipe"

  if [ "$rc" -eq 0 ]; then
    printf '\033[32m[rmc %s exit %s]\033[0m\n' "$seq" "$rc"
  else
    printf '\033[31m[rmc %s exit %s]\033[0m\n' "$seq" "$rc"
  fi

  printf '%s\n' "$rc" > "$rcfile.tmp"
  mv "$rcfile.tmp" "$rcfile"
  rm -f "$wdir/busy"
  tmux wait-for -U "$lock" 2>/dev/null || true
  lock=""
done
`

// execScript 构造一次完整执行：确认归属与窗口内联 runner 就绪、通过 base64 投递
// 命令脚本、用 tmux wait-for -L/-U 零轮询阻塞等待（带 watchdog 超时），
// 并直接读取本次命令的独立输出文件 out.<seq>.log。
//
// 本工具从不替 agent 中止窗口里还在跑的命令：窗口忙时返回 status 4 由调用方决定。
// 状态码：1=完成（含退出码），0=超时仍在跑，2=tmux 基建错误，3=会话不归本工具，4=窗口忙（命令未结束，复用被拒绝）。
func execScript(session string, window int, seq, command string, timeoutSeconds int) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(command))
	if timeoutSeconds < 1 {
		timeoutSeconds = 1
	}
	winStr := strconv.Itoa(window)
	target := fmt.Sprintf("%s:%d", session, window)
	lockName := fmt.Sprintf("rmc_lock_%s_%d_%s", session, window, seq)
	wakeChan := fmt.Sprintf("rmc_wake_%s_%d", session, window)
	// 只传 100 KiB 过 SSH（略大于 96 KiB 上限），由 cleanOutput 统一截断并附提示。
	readLimitBytes := strconv.Itoa(maxOutput + 4096)

	var b strings.Builder
	// 状态输出统一走 emit，保证解析端只见一条状态行。
	b.WriteString("emit() { echo '" + statusMarker + " '\"$1 $2\"; }\n")

	// 归属探测：1=本工具的会话可复用，0=存在但不属于本工具，空=不存在需新建。
	// 会话名不含空白与竖线，字段拆分安全。不用 tmux -t 探测，避开前缀误命中。
	// 用户选项在 tmux 格式串里必须写成 #{@rmc}，不带花括号是字面文本。
	probe := "tmux list-sessions -F '#S|#{" + managedOption + "}' 2>/dev/null | awk -F\"|\" -v n='" + session + "' '$1==n{print $2+0; exit}'"
	b.WriteString("info=$(" + probe + ")\n")
	b.WriteString("if [ \"$info\" = \"0\" ]; then emit 3 -; exit 0; fi\n")

	b.WriteString("base=\"/tmp/rmc-$(id -u)-" + session + "\"\n")
	b.WriteString("wdir=\"$base/w" + winStr + "\"\n")
	b.WriteString("mkdir -p \"$base\" \"$wdir\"\n")
	// 原子写入 runner.sh，避免同会话多窗口并发初始化时读到半截文件。
	b.WriteString("if [ ! -f \"$base/runner.sh\" ]; then\n")
	b.WriteString("  cat > \"$base/runner.sh.$$\" <<'__RMC_RUNNER_EOF__'\n")
	b.WriteString(runnerScriptContent)
	b.WriteString("__RMC_RUNNER_EOF__\n")
	b.WriteString("  chmod +x \"$base/runner.sh.$$\" 2>/dev/null || true\n")
	b.WriteString("  mv -f \"$base/runner.sh.$$\" \"$base/runner.sh\" 2>/dev/null || rm -f \"$base/runner.sh.$$\"\n")
	b.WriteString("fi\n")

	b.WriteString("if [ -z \"$info\" ]; then tmux new-session -d -s '" + session + "' -n init 'sleep 30' || true; fi\n")
	b.WriteString("if ! tmux list-windows -t '" + session + "' -F '#I' 2>/dev/null | grep -qx '" + winStr + "'; then\n")
	b.WriteString("  : > \"$wdir/runner.starting\"\n")
	b.WriteString("  tmux new-window -d -t '" + target + "' -n task \"sh '$base/runner.sh' '$wdir' '" + session + "' '" + winStr + "'\" || { emit 2 -; exit 0; }\n")
	b.WriteString("fi\n")

	// remain-on-exit、history-limit 只设在本会话，归属标记同样只设在本会话，不碰目标机全局配置。
	b.WriteString("tmux set-option -t '" + session + "' history-limit " + historyLimit + "\n")
	b.WriteString("tmux set-option -t '" + session + "' remain-on-exit on\n")
	b.WriteString("tmux set-window-option -t '" + target + "' remain-on-exit on\n")
	b.WriteString("tmux set-option -t '" + session + "' " + managedOption + " 1\n")

	// 窗口与 runner 状态守卫：
	// 1. 若有任务正在运行（busy 存在且 runner 存活），立即拒绝对该窗口的复用并报 status 4；
	// 2. 若窗口尚未启动 runner（如 init 占位）、pane 已死或 runner 进程不在，重建 runner 并等待就绪。
	b.WriteString("pdead=$(tmux display -p -t '" + target + "' '#{pane_dead}' 2>/dev/null) || { emit 2 -; exit 0; }\n")
	b.WriteString("rpid=$(cat \"$wdir/runner.pid\" 2>/dev/null)\n")
	b.WriteString("ralive=0\n")
	b.WriteString("if [ \"$pdead\" != \"1\" ] && [ -n \"$rpid\" ] && kill -0 \"$rpid\" 2>/dev/null; then ralive=1; fi\n")
	b.WriteString("if [ \"$ralive\" = \"1\" ] && [ -f \"$wdir/busy\" ]; then\n")
	b.WriteString("  bcmd=$(cat \"$wdir/busy\" 2>/dev/null)\n")
	b.WriteString("  emit 4 \"${bcmd:-running}\"\n")
	b.WriteString("  exit 0\n")
	b.WriteString("fi\n")
	b.WriteString("if [ \"$pdead\" = \"1\" ] || [ ! -f \"$wdir/runner.starting\" ] || { [ \"$ralive\" = \"0\" ] && [ -f \"$wdir/ready\" ]; }; then\n")
	b.WriteString("  rm -f \"$wdir/ready\" \"$wdir/busy\" \"$wdir/runner.pid\"\n")
	b.WriteString("  : > \"$wdir/runner.starting\"\n")
	b.WriteString("  tmux respawn-pane -k -t '" + target + "' \"sh '$base/runner.sh' '$wdir' '" + session + "' '" + winStr + "'\" || { emit 2 -; exit 0; }\n")
	b.WriteString("fi\n")
	b.WriteString("n=0\n")
	b.WriteString("while : ; do\n")
	b.WriteString("  rpid=$(cat \"$wdir/runner.pid\" 2>/dev/null)\n")
	b.WriteString("  pdead=$(tmux display -p -t '" + target + "' '#{pane_dead}' 2>/dev/null) || { emit 2 -; exit 0; }\n")
	b.WriteString("  if [ \"$pdead\" != \"1\" ] && [ -f \"$wdir/ready\" ] && [ -n \"$rpid\" ] && kill -0 \"$rpid\" 2>/dev/null; then break; fi\n")
	b.WriteString("  n=$((n+1))\n")
	b.WriteString("  if [ \"$n\" -ge " + strconv.Itoa(readyTicks) + " ]; then emit 2 -; exit 0; fi\n")
	b.WriteString("  sleep 0.04\n")
	b.WriteString("done\n")
	b.WriteString("if [ -f \"$wdir/busy\" ]; then bcmd=$(cat \"$wdir/busy\" 2>/dev/null); emit 4 \"${bcmd:-running}\"; exit 0; fi\n")

	// 命令体经 base64 传输后直接落盘，不经交互式 shell 键入，彻底消除转义/回显/copy-mode 干扰。
	b.WriteString("printf '%s\\n' '" + encoded + "' | base64 -d > \"$wdir/job." + seq + ".sh\" || { emit 2 -; exit 0; }\n")

	// 先在 tmux 服务端持有具名锁，再投递并唤醒 runner，避免完成信号与等待之间的竞争窗口。
	b.WriteString("tmux wait-for -L '" + lockName + "' 2>/dev/null || { emit 2 -; exit 0; }\n")
	b.WriteString("printf '%s\\n' '" + seq + "' > \"$wdir/pending.tmp\"\n")
	b.WriteString("mv \"$wdir/pending.tmp\" \"$wdir/pending\"\n")
	b.WriteString("n=0\n")
	b.WriteString("while [ -f \"$wdir/pending\" ]; do\n")
	b.WriteString("  tmux wait-for -S '" + wakeChan + "' 2>/dev/null || true\n")
	b.WriteString("  [ ! -f \"$wdir/pending\" ] && break\n")
	b.WriteString("  n=$((n+1))\n")
	b.WriteString("  if [ \"$n\" -ge 50 ]; then tmux wait-for -U '" + lockName + "' 2>/dev/null || true; rm -f \"$wdir/pending\"; emit 2 -; exit 0; fi\n")
	b.WriteString("  sleep 0.02\n")
	b.WriteString("done\n")

	// 启动远端超时 watchdog（子 shell 收到 TERM 时先杀 sleep，确保 SSH 连接立即释放不挂留孤儿 sleep）。
	b.WriteString("(\n")
	b.WriteString("  sleep " + strconv.Itoa(timeoutSeconds) + " &\n")
	b.WriteString("  spid=$!\n")
	b.WriteString("  trap 'kill \"$spid\" 2>/dev/null; exit 0' TERM INT\n")
	b.WriteString("  wait \"$spid\" 2>/dev/null && tmux wait-for -U '" + lockName + "' 2>/dev/null\n")
	b.WriteString(") >/dev/null 2>&1 &\n")
	b.WriteString("watchdog_pid=$!\n")

	b.WriteString("tmux wait-for -L '" + lockName + "' 2>/dev/null || true\n")
	b.WriteString("kill \"$watchdog_pid\" 2>/dev/null || true\n")
	b.WriteString("wait \"$watchdog_pid\" 2>/dev/null || true\n")
	b.WriteString("tmux wait-for -U '" + lockName + "' 2>/dev/null || true\n")

	b.WriteString("if [ -f \"$wdir/rc." + seq + "\" ]; then\n")
	b.WriteString("  code=$(cat \"$wdir/rc." + seq + "\" 2>/dev/null)\n")
	b.WriteString("  emit 1 \"${code:-0}\"\n")
	b.WriteString("else\n")
	b.WriteString("  pdead=$(tmux display -p -t '" + target + "' '#{pane_dead}' 2>/dev/null)\n")
	b.WriteString("  if [ -z \"$pdead\" ] || [ \"$pdead\" = \"1\" ]; then\n")
	b.WriteString("    emit 2 -\n")
	b.WriteString("    exit 0\n")
	b.WriteString("  fi\n")
	b.WriteString("  emit 0 -\n")
	b.WriteString("fi\n")
	b.WriteString("echo \"" + outputMarker + "\"\n")
	b.WriteString("head -c " + readLimitBytes + " \"$wdir/out." + seq + ".log\" 2>/dev/null || true\n")
	b.WriteString("exit 0\n")
	return b.String()
}

// parseStartResult 解析 execScript 的输出。状态 3 表示目标会话存在但不归本工具管理，拒绝复用。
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
	fields := strings.SplitN(statusLine, " ", 2)
	if len(fields) < 1 || fields[0] == "" {
		return res, fmt.Errorf("session %s: malformed status %q", session, statusLine)
	}
	res.Status = fields[0]
	if fields[0] == "3" {
		return res, fmt.Errorf("session %s: 已存在但缺少本工具的归属标记，疑似用户自建会话，拒绝复用或中止", session)
	}
	res.Dead = fields[0] == "1"
	if len(fields) > 1 {
		res.ExitCode = strings.TrimSpace(fields[1])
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

// readScript 读取最近一次命令的纯净输出尾部（out.<seq>.log），无独立日志时回退到捕获窗口历史。
// 窗口缺失时返回可识别的提示文本。
func readScript(session string, window int, lines int) string {
	if lines <= 0 {
		lines = 200
	}
	winStr := strconv.Itoa(window)
	target := fmt.Sprintf("%s:%d", session, window)
	wdir := fmt.Sprintf("/tmp/rmc-$(id -u)-%s/w%d", session, window)
	var b strings.Builder
	b.WriteString("tmux list-windows -t '" + session + "' -F '#I' 2>/dev/null | grep -qx '" + winStr + "' || { echo \"window " + winStr + " 不存在，可能已被复用清空或人工删除\"; exit 0; }\n")
	b.WriteString("wdir=\"" + wdir + "\"\n")
	b.WriteString("if [ -f \"$wdir/last_seq\" ]; then\n")
	b.WriteString("  seq=$(cat \"$wdir/last_seq\" 2>/dev/null)\n")
	b.WriteString("  if [ -n \"$seq\" ] && [ -f \"$wdir/out.$seq.log\" ]; then\n")
	b.WriteString("    tail -n " + strconv.Itoa(lines) + " \"$wdir/out.$seq.log\" 2>/dev/null\n")
	b.WriteString("    exit 0\n")
	b.WriteString("  fi\n")
	b.WriteString("fi\n")
	b.WriteString("tmux capture-pane -p -J -S -" + strconv.Itoa(lines) + " -t '" + target + "' 2>/dev/null || true\n")
	return b.String()
}

// killScript 删除本工具的会话或单个窗口并清理对应的远端临时目录，保护用户自建会话。
// 状态码 3 表示目标不属于本工具。
func killScript(session string, window int) string {
	var b strings.Builder
	probe := "tmux list-sessions -F '#S|#{" + managedOption + "}' 2>/dev/null | awk -F\"|\" -v n='" + session + "' '$1==n{print $2+0; exit}'"
	b.WriteString("info=$(" + probe + ")\n")
	// 只拒绝「存在但无标记」；会话不存在说明已干净（如与本进程首个 exec 并发时），幂等成功。
	b.WriteString("if [ \"$info\" = \"0\" ]; then echo \"会话 " + session + " 不归本工具管理（缺少归属标记），拒绝删除。\" >&2; exit 3; fi\n")
	b.WriteString("if [ -z \"$info\" ]; then exit 0; fi\n")
	b.WriteString("base=\"/tmp/rmc-$(id -u)-" + session + "\"\n")
	if window < 0 {
		b.WriteString("tmux kill-session -t '" + session + "' 2>/dev/null || true\n")
		b.WriteString("rm -rf \"$base\" 2>/dev/null || true\n")
	} else {
		b.WriteString("tmux kill-window -t '" + session + ":" + strconv.Itoa(window) + "' 2>/dev/null || true\n")
		b.WriteString("rm -rf \"$base/w" + strconv.Itoa(window) + "\" 2>/dev/null || true\n")
	}
	return b.String()
}
