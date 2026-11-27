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

func TestInstanceSessionStable(t *testing.T) {
	if !strings.HasPrefix(instanceSession, sessionPrefix) {
		t.Fatalf("instance session %q missing prefix", instanceSession)
	}
	if err := validateSession(instanceSession); err != nil {
		t.Fatalf("instance session %q invalid: %v", instanceSession, err)
	}
	other := newInstanceSession()
	if other == instanceSession {
		t.Fatal("two instances must get different session names")
	}
}

func TestStartScriptEmbeddsBase64Only(t *testing.T) {
	// 命令里的 shell 元字符不能直接出现在脚本里，只能以 base64 形式出现。
	dangerous := `echo "a b" ; rm -rf /tmp/x && echo $HOME 'quote'`
	script := startScript("ret-test", 0, dangerous, 10)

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
	script := startScript("mine", 2, "true", 10)
	if strings.Contains(script, "set-option -g") {
		t.Fatal("script must not touch global tmux options")
	}
	for _, want := range []string{
		"set-window-option -t 'mine:2' remain-on-exit on",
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
		script := startScript("ret-x", 1, "true", seconds)
		if !strings.Contains(script, want) {
			t.Errorf("timeout %d: want %q in script", seconds, want)
		}
	}
}

func TestStartScriptWindowLifecycle(t *testing.T) {
	// 窗口生命周期由槽位状态管理：脚本不再包含清理逻辑，删除只发生在 kill 与复用清空。
	script := startScript("ret-x", 3, "true", 10)
	if strings.Contains(script, "kill-window") || strings.Contains(script, "kill-session") {
		t.Error("start script must not delete windows; lifecycle is owned by slot states")
	}
	if !strings.Contains(script, "list-windows -t 'ret-x' -F '#I'") {
		t.Error("script must rebuild missing windows")
	}
	if !strings.Contains(script, "new-window -d -t 'ret-x:3'") {
		t.Error("script must create window via session:index target")
	}
}

func TestStartScriptReuseAndGuard(t *testing.T) {
	script := startScript("work", 0, "true", 10)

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
	script := killScript("work", -1)
	if !strings.Contains(script, `'$1==n{print $2+0; exit}'`) {
		t.Error("kill must probe ownership via exact name match")
	}
	if !strings.Contains(script, `= "0"`) || !strings.Contains(script, "exit 3") {
		t.Error("kill must refuse existing sessions without the managed marker")
	}
	if !strings.Contains(script, "then exit 0") {
		t.Error("kill must be idempotent when the session is absent")
	}
	if !strings.Contains(script, "kill-session -t 'work'") {
		t.Error("whole-session kill must kill the session")
	}
	if strings.Contains(script, "kill-window") {
		t.Error("whole-session kill must not use kill-window")
	}

	win := killScript("work", 2)
	if !strings.Contains(win, "kill-window -t 'work:2'") {
		t.Error("window kill must target session:window")
	}
	if strings.Contains(win, "kill-session") {
		t.Error("window kill must not kill the session")
	}
}

func TestSlotsAcquireRelease(t *testing.T) {
	m := &hostSlots{last: -1}
	for i := 0; i < maxSlots; i++ {
		w, reclaim := m.acquire()
		if w != i || reclaim {
			t.Fatalf("acquire %d: got window %d reclaim %v", i, w, reclaim)
		}
	}
	if w, _ := m.acquire(); w != -1 {
		t.Fatal("acquire on full table must fail")
	}
	// 超时转 orphan 后可以被回收复用。
	m.release(2, slotOrphan)
	w, reclaim := m.acquire()
	if w != 2 || !reclaim {
		t.Fatalf("orphan reclaim: got window %d reclaim %v", w, reclaim)
	}
	// 全 in-flight 时仍拒绝。
	if w, _ := m.acquire(); w != -1 {
		t.Fatal("acquire with all in-flight must fail")
	}
}

func TestSlotsBusyReport(t *testing.T) {
	m := &hostSlots{last: -1}
	if msg := m.busyReport(); msg != "" {
		t.Fatalf("empty table: %q", msg)
	}
	for i := 0; i < maxSlots; i++ {
		m.acquire()
	}
	m.release(1, slotOrphan)
	msg := m.busyReport()
	if !strings.Contains(msg, "window 0") || !strings.Contains(msg, "window 1") {
		t.Errorf("busy report = %q", msg)
	}
}

func TestSlotsSessionGoneAndDrop(t *testing.T) {
	m := &hostSlots{last: -1}
	m.acquire()
	m.sessionGone()
	if w, _ := m.acquire(); w != 0 {
		t.Fatal("sessionGone must reset all slots")
	}
	m.release(0, slotOrphan)
	m.dropWindow(0)
	if w, _ := m.acquire(); w != 0 {
		t.Fatal("dropWindow must free the slot")
	}
}

func TestParseStartResultRejectsForeign(t *testing.T) {
	raw := statusMarker + " 3 -\n"
	if _, err := parseStartResult("mine", raw); err == nil {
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

	res, err := parseStartResult("ret-a", raw)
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
	if res.Status != "1" {
		t.Errorf("status = %q, want 1", res.Status)
	}
}

func TestParseStartResultStillRunning(t *testing.T) {
	raw := statusMarker + " 0 -\n" + outputMarker + "\npartial"
	res, err := parseStartResult("ret-b", raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if res.Dead {
		t.Error("want Dead=false for timeout")
	}
	if res.Output != "partial" {
		t.Errorf("output = %q", res.Output)
	}
	if res.Status != "0" {
		t.Errorf("status = %q, want 0", res.Status)
	}
}

func TestParseStartResultMissingStatus(t *testing.T) {
	if _, err := parseStartResult("ret-c", "garbage only"); err == nil {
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
