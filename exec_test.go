package main

import (
	"strings"
	"testing"
)

func TestValidateHost(t *testing.T) {
	valid := []string{"nm21", "xiaomi-laptop", "192.168.1.63", "mac", "a.b-c_d"}
	for _, h := range valid {
		if err := validateHost(h); err != nil {
			t.Errorf("validateHost(%q) = %v, want nil", h, err)
		}
	}
	invalid := []string{"", "-bad", "has space", "semi;colon", "quote'x", "dollar$x", "back`tick", strings.Repeat("a", 300)}
	for _, h := range invalid {
		if err := validateHost(h); err == nil {
			t.Errorf("validateHost(%q) = nil, want error", h)
		}
	}
}

func TestValidateSession(t *testing.T) {
	valid := []string{"ret-abc123", "ret_1", "a", "A-b_9"}
	for _, s := range valid {
		if err := validateSession(s); err != nil {
			t.Errorf("validateSession(%q) = %v, want nil", s, err)
		}
	}
	invalid := []string{"", "-x", "has space", "semi;x", "dot.x", strings.Repeat("a", 65)}
	for _, s := range invalid {
		if err := validateSession(s); err == nil {
			t.Errorf("validateSession(%q) = nil, want error", s)
		}
	}
}

func TestNewSessionName(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		name := newSessionName()
		if !strings.HasPrefix(name, sessionPrefix) {
			t.Fatalf("name %q missing prefix", name)
		}
		if err := validateSession(name); err != nil {
			t.Fatalf("generated name %q invalid: %v", name, err)
		}
		if seen[name] {
			t.Fatalf("duplicate name %q", name)
		}
		seen[name] = true
	}
}

func TestStartScriptEmbeddsBase64Only(t *testing.T) {
	// 命令里的 shell 元字符不能直接出现在脚本里，只能以 base64 形式出现。
	dangerous := `echo "a b" ; rm -rf /tmp/x && echo $HOME 'quote'`
	script := startScript("ret-test", dangerous, 10, true)

	if strings.Contains(script, "rm -rf") {
		t.Fatal("raw command leaked into script")
	}
	if strings.Contains(script, "$HOME") {
		t.Fatal("raw variable leaked into script")
	}
	if !strings.Contains(script, "base64 -d|sh") {
		t.Fatal("script must decode base64 before executing")
	}
	if !strings.Contains(script, "ret-test") {
		t.Fatal("session name missing")
	}
	if !strings.Contains(script, "#{pane_dead} #{pane_dead_status}") {
		t.Fatal("status query missing")
	}
}

func TestStartScriptKeepsHostGlobals(t *testing.T) {
	// remain-on-exit 与归属标记只能落在本工具自己的会话上，不能改目标机的全局配置。
	script := startScript("mine", "true", 10, true)
	if strings.Contains(script, "set-option -g") {
		t.Fatal("script must not touch global tmux options")
	}
	for _, want := range []string{
		"set-window-option -t 'mine:0' remain-on-exit on",
		"set-option -t 'mine' " + managedOption + " 1",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q", want)
		}
	}
}

func TestStartScriptTimeoutTicks(t *testing.T) {
	cases := map[int]string{
		1:   "-ge 5",
		120: "-ge 600",
		0:   "-ge 1",
		-5:  "-ge 1",
	}
	for seconds, want := range cases {
		script := startScript("ret-x", "true", seconds, false)
		if !strings.Contains(script, want) {
			t.Errorf("timeout %d: want %q in script", seconds, want)
		}
	}
}

func TestStartScriptAutoCleanup(t *testing.T) {
	// keep=false：已结束的会话由远端脚本就地删除，且必须以防务方式仅针对已结束分支执行。
	script := startScript("ret-x", "true", 10, false)
	if !strings.Contains(script, `if [ "$dead" = "1" ]; then tmux kill-session -t 'ret-x'`) {
		t.Error("keep=false script must delete finished session on the remote side")
	}

	// keep=true：脚本不应包含任何删除逻辑。
	kept := startScript("ret-x", "true", 10, true)
	if strings.Contains(kept, "kill-session") {
		t.Error("keep=true script must not kill the session")
	}
}

func TestStartScriptReuseAndGuard(t *testing.T) {
	script := startScript("work", "true", 10, true)

	// 复用探测必须用 list-sessions + 精确名比对，不能用 -t 探测，避开前缀误命中。
	if !strings.Contains(script, "list-sessions -F '#S|#{"+managedOption+"}'") {
		t.Error("script must probe ownership via list-sessions")
	}
	if !strings.Contains(script, `'$1==n{print $2+0; exit}'`) {
		t.Error("ownership probe must compare exact session name")
	}

	// 已存在但无归属标记：拒绝复用，不得对会话执行任何写操作。
	if !strings.Contains(script, `then echo "`+statusMarker+` 3`) {
		t.Fatal("script must reject foreign sessions with status 3")
	}
}

func TestKillScriptGuard(t *testing.T) {
	script := killScript("work")
	if !strings.Contains(script, `'$1==n{print $2+0; exit}'`) {
		t.Error("kill must probe ownership via exact name match")
	}
	if !strings.Contains(script, `!= "1"`) || !strings.Contains(script, "exit 3") {
		t.Error("kill must refuse sessions without the managed marker")
	}
}

func TestParseStartResultRejectsForeign(t *testing.T) {
	raw := statusMarker + " 3 -\n"
	if _, err := parseStartResult("mine", raw, true); err == nil {
		t.Fatal("status 3 must be an error")
	}
}

func TestParseStartResult(t *testing.T) {
	raw := strings.Join([]string{
		"some noise",
		statusMarker + " 1 7",
		outputMarker,
		"line one",
		"line two",
	}, "\n")

	res, err := parseStartResult("ret-a", raw, true)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !res.Dead {
		t.Error("want Dead=true")
	}
	if res.ExitCode != "7" {
		t.Errorf("exit code = %q, want 7", res.ExitCode)
	}
	if res.Output != "line one\nline two" {
		t.Errorf("output = %q", res.Output)
	}
	if !res.Kept {
		t.Error("keep=true must keep the session")
	}

	// keep=false 且已结束：会话已被远端删除，Kept 应为 false。
	res, err = parseStartResult("ret-a", raw, false)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if res.Kept {
		t.Error("keep=false with dead session must not be kept")
	}
}

func TestParseStartResultStillRunning(t *testing.T) {
	raw := statusMarker + " 0 -\n" + outputMarker + "\npartial"
	res, err := parseStartResult("ret-b", raw, false)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if res.Dead {
		t.Error("want Dead=false for timeout")
	}
	if res.Output != "partial" {
		t.Errorf("output = %q", res.Output)
	}
	// 仍在运行的会话必须保留，不管 keep 是什么。
	if !res.Kept {
		t.Error("running session must always be kept")
	}
}

func TestParseStartResultMissingStatus(t *testing.T) {
	if _, err := parseStartResult("ret-c", "garbage only", true); err == nil {
		t.Fatal("want error when status marker is absent")
	}
}

func TestCleanOutputStripsDeadBanner(t *testing.T) {
	raw := "hello\nPane is dead (status 7, Thu Nov 26 19:46:32 2026)\n\n\n"
	got, truncated := cleanOutput(raw)
	if got != "hello" {
		t.Errorf("cleanOutput = %q, want %q", got, "hello")
	}
	if truncated {
		t.Error("want truncated=false")
	}
}

func TestCleanOutputTruncates(t *testing.T) {
	raw := strings.Repeat("x", maxOutput+100)
	got, truncated := cleanOutput(raw)
	if !truncated {
		t.Error("want truncated=true")
	}
	if !strings.HasSuffix(got, "[output truncated at 96 KiB]") {
		t.Error("missing truncation notice")
	}
}

func TestParseSessionList(t *testing.T) {
	// 最后一段是归属标记：只有带标记的会话才属于本工具，与会话名无关。
	raw := "ret-a\t0\t1795693592\tbash\t1\n" +
		"mcp-test\t0\t1795693600\tbash\t1\n" +
		"other\t0\t1795693601\tbash\t\n" +
		"devnull_guard\t1\t1795693610\tsh\t0\n\n"
	got := parseSessionList(raw)
	if len(got) != 2 {
		t.Fatalf("got %d sessions, want 2: %+v", len(got), got)
	}
	if got[0].Name != "ret-a" || got[0].Dead {
		t.Errorf("first = %+v", got[0])
	}
	if got[1].Name != "mcp-test" || got[1].Dead {
		t.Errorf("second = %+v", got[1])
	}
}
