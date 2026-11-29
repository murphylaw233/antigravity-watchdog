//go:build windows

package ui

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/engine"
	"github.com/murphylaw233/antigravity-watchdog/internal/ipc"
	"github.com/murphylaw233/antigravity-watchdog/internal/procnet"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
	"github.com/murphylaw233/antigravity-watchdog/internal/wfp"
	"golang.org/x/sys/windows"
)

func TestBuildTrayMenuModelAllStates(t *testing.T) {
	t.Run("normal_unknown_probe", func(t *testing.T) {
		st := state.Default()
		model := BuildTrayMenuModel(st, false, false, time.Time{}, "", 0)

		if model.State != state.StateNormal || model.IconColor != "green" {
			t.Fatalf("got state=%q color=%q, want NORMAL/green", model.State, model.IconColor)
		}
		if !strings.Contains(model.SummaryLine1, "状态: 正常") {
			t.Fatalf("unexpected SummaryLine1: %q", model.SummaryLine1)
		}
		if model.SummaryLine2 != "在途拦截: 未触发 | WFP 闸门: 关闭 | 单任务保护: 关" {
			t.Fatalf("unexpected SummaryLine2: %q", model.SummaryLine2)
		}
		if model.ProbeLine != "网络探针: 未知 (上次成功: 无)" {
			t.Fatalf("unexpected ProbeLine: %q", model.ProbeLine)
		}
		if model.TodayTokensLine != "今日监控 Token: 0 (只读估算)" {
			t.Fatalf("unexpected TodayTokensLine: %q", model.TodayTokensLine)
		}
		assertTodayTokensUnderProbe(t, model.Items, model.ProbeLine, model.TodayTokensLine)
		if model.PausedCount != 0 {
			t.Fatalf("PausedCount = %d, want 0", model.PausedCount)
		}

		subItem := findMenuItem(t, model.Items, TrayItemSubmenu)
		if subItem.Enabled || len(subItem.Children) != 0 {
			t.Fatalf("expected disabled empty submenu, got %+v", subItem)
		}
		incItem := findMenuItemByID(t, model.Items, cmdIDOpenIncident)
		if incItem.Enabled {
			t.Fatalf("expected open incident item disabled when LatestIncident is empty")
		}
	})

	t.Run("degraded_reachable_probe", func(t *testing.T) {
		st := state.Default()
		st.GlobalState = state.StateDegraded
		st.InFlightConversations["conv-1"] = state.InFlightConversation{
			StartedAt: "2026-11-28T10:00:00Z",
		}
		lastOK := time.Date(2026, 11, 28, 14, 22, 10, 0, time.Local)
		model := BuildTrayMenuModel(st, true, true, lastOK, "", 1200)

		if model.State != state.StateDegraded || model.IconColor != "yellow" {
			t.Fatalf("got state=%q color=%q, want DEGRADED/yellow", model.State, model.IconColor)
		}
		if !strings.Contains(model.SummaryLine1, "波动观察中") {
			t.Fatalf("unexpected SummaryLine1: %q", model.SummaryLine1)
		}
		if model.SummaryLine2 != "在途拦截: 观察中 | WFP 闸门: 关闭 | 单任务保护: 关" {
			t.Fatalf("unexpected SummaryLine2: %q", model.SummaryLine2)
		}
		wantProbe := fmt.Sprintf("网络探针: 可达 (上次成功: %s)", lastOK.Local().Format("15:04:05"))
		if model.ProbeLine != wantProbe {
			t.Fatalf("ProbeLine = %q, want %q", model.ProbeLine, wantProbe)
		}
		if model.TodayTokensLine != "今日监控 Token: 1.2K (只读估算)" {
			t.Fatalf("unexpected TodayTokensLine: %q", model.TodayTokensLine)
		}
		assertTodayTokensUnderProbe(t, model.Items, model.ProbeLine, model.TodayTokensLine)
	})

	t.Run("tripped_wfp_active_with_paused_and_incident", func(t *testing.T) {
		st := state.Default()
		st.GlobalState = state.StateTripped
		st.WFPGateActive = true
		st.TripID = "trip-42"
		st.TripCategory = engine.CategoryNetworkConsecutive
		st.TripReason = "upstream HTTPS probe failed 3 times"
		st.PausedConversations["conv-b"] = state.PausedConversation{
			Reason:   "BUDGET_EXCEEDED",
			PausedAt: "2026-11-28T14:20:00Z",
		}
		st.PausedConversations["conv-a"] = state.PausedConversation{
			Reason:   "NO_PROGRESS",
			PausedAt: "2026-11-28T14:21:00Z",
		}

		lastOK := time.Date(2026, 11, 28, 14, 15, 0, 0, time.Local)
		incPath := `C:\ProgramData\AntigravityWatchdog\incidents\20261128T142200Z_trip-42.json`
		model := BuildTrayMenuModel(st, false, true, lastOK, incPath, 12_400_000)

		if model.State != state.StateTripped || model.IconColor != "red" {
			t.Fatalf("got state=%q color=%q, want TRIPPED/red", model.State, model.IconColor)
		}
		if !strings.Contains(model.SummaryLine1, "已熔断") || !strings.Contains(model.SummaryLine1, engine.CategoryNetworkConsecutive) {
			t.Fatalf("unexpected SummaryLine1: %q", model.SummaryLine1)
		}
		if model.SummaryLine2 != "在途拦截: 已锁定全部会话 | WFP 闸门: 开启 | 单任务保护: 关" {
			t.Fatalf("unexpected SummaryLine2: %q", model.SummaryLine2)
		}
		if !strings.HasPrefix(model.ProbeLine, "网络探针: 不可达 (上次成功: ") {
			t.Fatalf("unexpected ProbeLine: %q", model.ProbeLine)
		}
		if model.TodayTokensLine != "今日监控 Token: 12.4M (只读估算)" {
			t.Fatalf("unexpected TodayTokensLine: %q", model.TodayTokensLine)
		}
		assertTodayTokensUnderProbe(t, model.Items, model.ProbeLine, model.TodayTokensLine)
		if model.PausedCount != 2 {
			t.Fatalf("PausedCount = %d, want 2", model.PausedCount)
		}
		if model.PausedConversations[0].ConversationID != "conv-a" || model.PausedConversations[1].ConversationID != "conv-b" {
			t.Fatalf("paused conversations not deterministically sorted: %+v", model.PausedConversations)
		}

		subItem := findMenuItem(t, model.Items, TrayItemSubmenu)
		if !subItem.Enabled || len(subItem.Children) != 2 {
			t.Fatalf("expected enabled submenu with 2 children, got %+v", subItem)
		}
		action, convID, _ := resolveMenuCommand(model, subItem.Children[0].ID)
		if action != "resume_conversation" || convID != "conv-a" {
			t.Fatalf("resolveMenuCommand(%d) = (%q, %q), want (resume_conversation, conv-a)", subItem.Children[0].ID, action, convID)
		}

		incItem := findMenuItemByID(t, model.Items, cmdIDOpenIncident)
		if !incItem.Enabled {
			t.Fatal("expected open incident item enabled when LatestIncident is present")
		}
	})
}

func TestFindLatestIncidentFile(t *testing.T) {
	if got := FindLatestIncidentFile(filepath.Join(t.TempDir(), "missing")); got != "" {
		t.Fatalf("expected empty result for missing dir, got %q", got)
	}

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "nested.json"), 0o755); err != nil {
		t.Fatalf("mkdir nested.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ignore.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write ignore.txt: %v", err)
	}

	oldFile := filepath.Join(dir, "20261128T080000Z_trip-1.json")
	newFile := filepath.Join(dir, "20261128T090000Z_trip-2.json")
	if err := os.WriteFile(oldFile, []byte(`{"trip_id":"trip-1"}`), 0o644); err != nil {
		t.Fatalf("write oldFile: %v", err)
	}
	if err := os.WriteFile(newFile, []byte(`{"trip_id":"trip-2"}`), 0o644); err != nil {
		t.Fatalf("write newFile: %v", err)
	}

	older := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	if err := os.Chtimes(oldFile, older, older); err != nil {
		t.Fatalf("chtimes oldFile: %v", err)
	}
	if err := os.Chtimes(newFile, newer, newer); err != nil {
		t.Fatalf("chtimes newFile: %v", err)
	}

	if got := FindLatestIncidentFile(dir); got != newFile {
		t.Fatalf("FindLatestIncidentFile = %q, want %q", got, newFile)
	}
}

func TestWin32StructSizesAndIconLifecycle(t *testing.T) {
	if got := unsafe.Sizeof(notifyIconDataW{}); got != 976 {
		t.Fatalf("sizeof(notifyIconDataW) = %d, want 976", got)
	}
	if got := unsafe.Sizeof(wndClassExW{}); got != 80 {
		t.Fatalf("sizeof(wndClassExW) = %d, want 80", got)
	}
	if got := unsafe.Sizeof(winMsg{}); got != 48 {
		t.Fatalf("sizeof(winMsg) = %d, want 48", got)
	}

	for _, c := range [][6]uint8{
		{0x22, 0xC5, 0x5E, 0x15, 0x80, 0x3D},
		{0xF5, 0x9E, 0x0B, 0xB4, 0x53, 0x09},
		{0xEF, 0x44, 0x44, 0xB9, 0x1C, 0x1C},
	} {
		hIcon, err := createCircleIcon(c[0], c[1], c[2], c[3], c[4], c[5])
		if err != nil {
			t.Fatalf("createCircleIcon failed: %v", err)
		}
		if hIcon == 0 {
			t.Fatal("createCircleIcon returned zero handle")
		}
		destroyIconHandle(hIcon)
	}
}

type noopTestWFP struct {
	mu     sync.Mutex
	active bool
}

var _ wfp.Gate = (*noopTestWFP)(nil)

func (g *noopTestWFP) Engage(string, []uint32) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active = true
	return 0, nil
}

func (g *noopTestWFP) RebindPIDs(string, []uint32) (int, error) {
	return 0, nil
}

func (g *noopTestWFP) Disengage() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active = false
	return nil
}

func (g *noopTestWFP) Active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

type noopTestProcNet struct{}

func (noopTestProcNet) FindLanguageServer(string) ([]procnet.ServerProcess, error) {
	return nil, nil
}

func (noopTestProcNet) ListNonLoopbackTCP4(uint32) ([]procnet.TCPEntry, error) {
	return nil, nil
}

func TestStandaloneCoordinatorIPCRoundTrip(t *testing.T) {
	dataDir := t.TempDir()
	stInit := state.Default()
	stInit.PausedConversations["conv-paused-1"] = state.PausedConversation{
		Reason:   "NO_PROGRESS",
		PausedAt: "2026-11-28T10:00:00Z",
	}
	if err := state.SaveAtomic(filepath.Join(dataDir, "state.json"), stInit); err != nil {
		t.Fatalf("SaveAtomic initial state: %v", err)
	}

	userSID := currentUserSIDForTest(t)
	strictSDDL := ipc.BuildPipeSDDL(userSID)
	if !strings.Contains(strictSDDL, "(A;;GA;;;"+userSID+")") {
		t.Fatalf("BuildPipeSDDL(%q) = %q, missing user SID ACE", userSID, strictSDDL)
	}

	cfg := config.Default(t.TempDir(), userSID)
	cfg.BehaviorGuard.Enabled = true
	cfg.AntigravityServerExeName = "nonexistent-test-language-server.exe"
	cfg.Probe.Endpoints = nil

	sink := newTrayToastSink(newServiceLogNotifier(dataDir))
	coord, err := engine.NewCoordinator(cfg, dataDir, engine.CoordinatorDeps{
		WFP:      &noopTestWFP{},
		ProcNet:  noopTestProcNet{},
		Notifier: sink,
	})
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}
	defer func() {
		_ = coord.Close()
	}()

	pipeName := fmt.Sprintf(`\\.\pipe\ag-watchdog-ui-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	ln, err := ipc.ListenOn(pipeName, testPipeSDDLForCurrentProcess(t, userSID), coord.HandleIPC)
	if err != nil {
		t.Fatalf("ListenOn: %v", err)
	}
	defer ln.Close()

	// 1. OpStatus reflects restored paused conversation.
	reply, err := ipc.Call(pipeName, ipc.Message{Op: ipc.OpStatus}, time.Second)
	if err != nil || !reply.OK || reply.State == nil {
		t.Fatalf("OpStatus failed: reply=%+v err=%v", reply, err)
	}
	if _, ok := reply.State.PausedConversations["conv-paused-1"]; !ok {
		t.Fatalf("expected restored conv-paused-1 in OpStatus, got %+v", reply.State.PausedConversations)
	}

	// 2. OpResumeConversation clears paused conversation & grants extra budget.
	reply, err = ipc.Call(pipeName, ipc.Message{
		Op:               ipc.OpResumeConversation,
		ConversationID:   "conv-paused-1",
		GrantExtraBudget: true,
	}, time.Second)
	if err != nil || !reply.OK || reply.State == nil {
		t.Fatalf("OpResumeConversation failed: reply=%+v err=%v", reply, err)
	}
	if _, ok := reply.State.PausedConversations["conv-paused-1"]; ok {
		t.Fatalf("expected conv-paused-1 removed after resume, got %+v", reply.State.PausedConversations)
	}

	// 3. OpProbeReport updates Coordinator probe outcome cleanly.
	reply, err = ipc.Call(pipeName, ipc.Message{
		Op: ipc.OpProbeReport,
		Probe: &ipc.ProbeReport{
			Reachable: true,
			CheckedAt: time.Now().UTC().Format(time.RFC3339),
			Source:    "tray-test",
		},
	}, time.Second)
	if err != nil || !reply.OK {
		t.Fatalf("OpProbeReport failed: reply=%+v err=%v", reply, err)
	}
	if !coord.LastProbeOutcome().Reachable {
		t.Fatal("expected LastProbeOutcome.Reachable == true")
	}

	// 4. OpTrip transitions to TRIPPED and writes an incident file.
	reply, err = ipc.Call(pipeName, ipc.Message{
		Op:     ipc.OpTrip,
		Reason: "ui integration test trip",
	}, time.Second)
	if err != nil || !reply.OK || reply.State == nil {
		t.Fatalf("OpTrip failed: reply=%+v err=%v", reply, err)
	}
	if reply.State.GlobalState != state.StateTripped || reply.TripID == "" {
		t.Fatalf("unexpected OpTrip state: %+v", reply)
	}
	if inc := FindLatestIncidentFile(filepath.Join(dataDir, "incidents")); inc == "" {
		t.Fatal("expected incident file created after OpTrip")
	}

	// 5. OpUnlock restores NORMAL state and logs toast notification.
	reply, err = ipc.Call(pipeName, ipc.Message{
		Op:     ipc.OpUnlock,
		Reason: "test-operator",
	}, time.Second)
	if err != nil || !reply.OK || reply.State == nil {
		t.Fatalf("OpUnlock failed: reply=%+v err=%v", reply, err)
	}
	if reply.State.GlobalState != state.StateNormal {
		t.Fatalf("expected NORMAL after OpUnlock, got %q", reply.State.GlobalState)
	}

	drained := sink.drain()
	if len(drained) == 0 {
		t.Fatal("expected queued toast notifications from Coordinator")
	}
	logBytes, err := os.ReadFile(filepath.Join(dataDir, "logs", "watchdog.log"))
	if err != nil {
		t.Fatalf("read watchdog.log: %v", err)
	}
	if !strings.Contains(string(logBytes), "[TOAST/") {
		t.Fatalf("expected [TOAST/ entries in watchdog.log, got %q", string(logBytes))
	}
}

func TestAdaptiveProbingBackoffAndIdleToActiveWakeup(t *testing.T) {
	var clkMu sync.Mutex
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		defer clkMu.Unlock()
		now = now.Add(d)
	}

	cfg := config.Default("", "")
	cfg.Probe.Endpoints = []string{"https://example.invalid"}
	cfg.Probe.ActiveIntervalSec = 8
	cfg.Probe.IdleIntervalSec = 60

	probed := make(chan time.Time, 8)
	tr := &trayRuntime{
		opts: trayOptions{
			cfg:     cfg,
			dataDir: t.TempDir(),
			directControl: func(msg ipc.Message) ipc.Reply {
				return ipc.Reply{OK: true}
			},
		},
		nowFn: getNow,
		probeFn: func(context.Context, []string, *url.URL, time.Duration) (bool, string) {
			probed <- getNow()
			return true, ""
		},
		currentState:  state.Default(),
		prevPausedIDs: make(map[string]struct{}),
		toastSink:     newTrayToastSink(nil),
		probeWakeCh:   make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
	}

	// 1. Initial idle state begins at 60s.
	idle0 := state.Default()
	idle0.UpdatedAt = getNow().Format(time.RFC3339)
	tr.applyStateObservation(idle0, false)
	if got := tr.nextProbeInterval(); got != 60*time.Second {
		t.Fatalf("initial idle interval = %v, want 60s", got)
	}

	// 2. Active conversation switches interval to 8s and queues wakeup.
	advance(2 * time.Second)
	active1 := state.Default()
	active1.InFlightConversations["conv-1"] = state.InFlightConversation{StartedAt: getNow().Format(time.RFC3339)}
	active1.UpdatedAt = getNow().Format(time.RFC3339)
	tr.applyStateObservation(active1, false)
	if got := tr.nextProbeInterval(); got != 8*time.Second {
		t.Fatalf("active interval = %v, want 8s", got)
	}
	select {
	case <-tr.probeWakeCh:
	default:
		t.Fatal("expected probeWakeCh signal on idle->active transition")
	}

	// 3. Conversation finishes -> cooldown keeps 8s, then repeated idle OpStatus polls with advancing UpdatedAt
	// MUST NOT reset lastActivitySeen, allowing backoff to 60s after 60s cooldown.
	advance(2 * time.Second)
	idleDone := state.Default()
	idleDone.UpdatedAt = getNow().Format(time.RFC3339)
	tr.applyStateObservation(idleDone, false)
	if got := tr.nextProbeInterval(); got != 8*time.Second {
		t.Fatalf("during cooldown interval = %v, want 8s", got)
	}

	for i := 0; i < 32; i++ {
		advance(2 * time.Second)
		pollIdle := state.Default()
		pollIdle.UpdatedAt = getNow().Format(time.RFC3339Nano)
		tr.applyStateObservation(pollIdle, false)
	}
	if got := tr.nextProbeInterval(); got != 60*time.Second {
		t.Fatalf("after 64s of UpdatedAt-only OpStatus polls, interval = %v, want 60s", got)
	}

	// 4. Verify live runProbeLoop sleeps on 60s idle timer and wakes immediately (<500ms) on idle->active transition.
	tr.wg.Add(1)
	go func() {
		defer tr.wg.Done()
		tr.runProbeLoop()
	}()
	defer tr.stopWorkers()

	select {
	case <-probed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial probe in runProbeLoop")
	}

	// Another idle OpStatus poll with advancing UpdatedAt must not wake probe loop.
	advance(2 * time.Second)
	idleAgain := state.Default()
	idleAgain.UpdatedAt = getNow().Format(time.RFC3339Nano)
	tr.applyStateObservation(idleAgain, false)
	select {
	case ts := <-probed:
		t.Fatalf("unexpected probe %v during idle UpdatedAt-only poll", ts)
	case <-time.After(80 * time.Millisecond):
	}

	// Transitioning back to active (in-flight or DEGRADED) must wake runProbeLoop immediately and restore 8s.
	advance(2 * time.Second)
	active2 := state.Default()
	active2.InFlightConversations["conv-2"] = state.InFlightConversation{StartedAt: getNow().Format(time.RFC3339)}
	active2.UpdatedAt = getNow().Format(time.RFC3339Nano)
	tr.applyStateObservation(active2, false)

	select {
	case <-probed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("runProbeLoop did not wake immediately on idle->active transition")
	}
	if got := tr.nextProbeInterval(); got != 8*time.Second {
		t.Fatalf("post-wake interval = %v, want 8s", got)
	}
}

func TestEstimateTodayTokens(t *testing.T) {
	if got := EstimateTodayTokens("", time.Now()); got != 0 {
		t.Fatalf("empty geminiRoot got %d, want 0", got)
	}
	if got := EstimateTodayTokens(filepath.Join(t.TempDir(), "missing"), time.Now()); got != 0 {
		t.Fatalf("missing geminiRoot got %d, want 0", got)
	}

	geminiRoot := t.TempDir()
	brainRoot := filepath.Join(geminiRoot, "antigravity", "brain")

	loc := time.FixedZone("UTC+8", 8*3600)
	now := time.Date(2026, 11, 28, 15, 0, 0, 0, loc)
	yesterday := now.Add(-24 * time.Hour)

	writeTranscript := func(convID, content string, modTime time.Time) {
		p := filepath.Join(brainRoot, convID, ".system_generated", "logs", "transcript.jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		if err := os.Chtimes(p, modTime, modTime); err != nil {
			t.Fatalf("chtimes %s: %v", p, err)
		}
	}

	// Today's file: mixes today turn (1500), empty-timestamp turn (500), yesterday turn (excluded), and fault (excluded).
	todayLines := strings.Join([]string{
		fmt.Sprintf(`{"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":%q,"input_tokens":1000,"output_tokens":200,"cache_read_tokens":300}`, now.Add(-2*time.Hour).Format(time.RFC3339)),
		`{"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","input_tokens":500,"output_tokens":0,"cache_read_tokens":0}`,
		fmt.Sprintf(`{"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":%q,"input_tokens":90000,"output_tokens":1000,"cache_read_tokens":0}`, yesterday.Format(time.RFC3339)),
		fmt.Sprintf(`{"source":"SYSTEM","type":"ERROR_MESSAGE","created_at":%q,"error":"code 503 API error (attempt 1)","input_tokens":9999}`, now.Format(time.RFC3339)),
		`{not-valid-json`,
	}, "\n") + "\n"
	writeTranscript("conv-today", todayLines, now)

	// Yesterday's file: skipped because ModTime is not today.
	yesterdayLines := fmt.Sprintf(`{"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":%q,"input_tokens":50000}`+"\n", now.Format(time.RFC3339))
	writeTranscript("conv-yesterday", yesterdayLines, yesterday)

	if got := EstimateTodayTokens(geminiRoot, now); got != 2000 {
		t.Fatalf("EstimateTodayTokens = %d, want 2000", got)
	}

	for _, tc := range []struct {
		tokens int64
		want   string
	}{
		{0, "0"},
		{420, "420"},
		{1200, "1.2K"},
		{12_400_000, "12.4M"},
		{1_500_000_000, "1.5B"},
	} {
		if got := formatTokenCount(tc.tokens); got != tc.want {
			t.Fatalf("formatTokenCount(%d) = %q, want %q", tc.tokens, got, tc.want)
		}
	}
}

func assertTodayTokensUnderProbe(t *testing.T, items []TrayMenuItem, probeLine, tokensLine string) {
	t.Helper()
	for i := range items {
		if items[i].Text == probeLine {
			if i+1 >= len(items) {
				t.Fatalf("expected item after probeLine %q", probeLine)
			}
			next := items[i+1]
			if next.Kind != TrayItemInfo || next.Enabled || next.Text != tokensLine {
				t.Fatalf("item under probeLine = %+v, want disabled info %q", next, tokensLine)
			}
			return
		}
	}
	t.Fatalf("probeLine %q not found in menu items", probeLine)
}

func findMenuItem(t *testing.T, items []TrayMenuItem, kind TrayMenuItemKind) TrayMenuItem {
	t.Helper()
	for _, it := range items {
		if it.Kind == kind {
			return it
		}
	}
	t.Fatalf("menu item of kind %q not found", kind)
	return TrayMenuItem{}
}

func findMenuItemByID(t *testing.T, items []TrayMenuItem, id uint16) TrayMenuItem {
	t.Helper()
	for _, it := range items {
		if it.ID == id {
			return it
		}
	}
	t.Fatalf("menu item with ID %d not found", id)
	return TrayMenuItem{}
}

func currentUserSIDForTest(t *testing.T) string {
	t.Helper()
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser: %v", err)
	}
	return tu.User.Sid.String()
}

func testPipeSDDLForCurrentProcess(t *testing.T, userSID string) string {
	t.Helper()
	sddl := ipc.BuildPipeSDDL(userSID)

	tok := windows.GetCurrentProcessToken()
	const (
		tokenIsAppContainer    = 29
		tokenAppContainerSidID = 31
	)
	var isAC, retLen uint32
	if err := windows.GetTokenInformation(tok, tokenIsAppContainer, (*byte)(unsafe.Pointer(&isAC)), 4, &retLen); err != nil || isAC == 0 {
		return sddl
	}

	var needed uint32
	_ = windows.GetTokenInformation(tok, tokenAppContainerSidID, nil, 0, &needed)
	if needed == 0 {
		return sddl
	}
	buf := make([]byte, needed)
	if err := windows.GetTokenInformation(tok, tokenAppContainerSidID, &buf[0], needed, &needed); err != nil {
		t.Fatalf("GetTokenInformation(TokenAppContainerSid): %v", err)
	}
	type tokenAppContainerInfo struct {
		TokenAppContainer *windows.SID
	}
	info := (*tokenAppContainerInfo)(unsafe.Pointer(&buf[0]))
	if info.TokenAppContainer == nil {
		return sddl
	}
	return sddl + "(A;;GA;;;" + info.TokenAppContainer.String() + ")S:(ML;;NW;;;LW)"
}

func TestServiceTrayModeRelaysBehaviorAlertsOverOpStatus(t *testing.T) {
	dataDir := t.TempDir()
	userSID := currentUserSIDForTest(t)
	cfg := config.Default(t.TempDir(), userSID)
	cfg.BehaviorGuard.Enabled = true
	cfg.AntigravityServerExeName = "nonexistent-test-language-server.exe"
	cfg.Probe.Endpoints = nil

	coord, err := engine.NewCoordinator(cfg, dataDir, engine.CoordinatorDeps{
		WFP:      &noopTestWFP{},
		ProcNet:  noopTestProcNet{},
		Notifier: newServiceLogNotifier(dataDir),
	})
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}
	defer func() {
		_ = coord.Close()
	}()

	pipeName := fmt.Sprintf(`\\.\pipe\ag-watchdog-tray-alerts-%d-%d`, os.Getpid(), time.Now().UnixNano())
	ln, err := ipc.ListenOn(pipeName, testPipeSDDLForCurrentProcess(t, userSID), coord.HandleIPC)
	if err != nil {
		t.Fatalf("ListenOn: %v", err)
	}
	defer ln.Close()

	// Tray in service + tray mode (directControl == nil).
	sink := newTrayToastSink(nil)
	tr := &trayRuntime{
		opts: trayOptions{
			cfg:      cfg,
			dataDir:  dataDir,
			pipeName: pipeName,
		},
		nowFn:         func() time.Time { return time.Now().UTC() },
		currentState:  state.Default(),
		prevPausedIDs: make(map[string]struct{}),
		toastSink:     sink,
		probeWakeCh:   make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
	}

	// First status poll initializes alert cursor without replaying pre-connect alerts.
	tr.refreshStatusOnce(true)
	if initial := sink.drain(); len(initial) != 0 {
		t.Fatalf("expected 0 toasts on initial NORMAL sync, got %+v", initial)
	}

	// Trigger Domain C BehaviorForceAsk (10x repeat_tool).
	coord.HandleHookEvent(ipc.Message{
		Op: ipc.OpHookEvent,
		Hook: &ipc.HookPayload{
			HookEventName:  "PreInvocation",
			ConversationID: "conv-tray-alerts-1234",
			WorkspacePaths: []string{`D:\Work\AlphaApp`},
			LastUserInput:  "运行构建并轮询",
		},
	})
	for i := 1; i <= 10; i++ {
		coord.HandleHookEvent(ipc.Message{
			Op: ipc.OpHookEvent,
			Hook: &ipc.HookPayload{
				HookEventName:  "PreToolUse",
				ConversationID: "conv-tray-alerts-1234",
				ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "a.go"}},
			},
		})
	}

	tr.refreshStatusOnce(true)
	gotAlerts := sink.drain()
	if len(gotAlerts) != 1 {
		t.Fatalf("expected 1 relayed Domain C toast (at 10x), got %+v", gotAlerts)
	}
	if gotAlerts[0].title != "Watchdog 重复工具调用确认" ||
		!strings.Contains(gotAlerts[0].body, "AlphaApp") ||
		!strings.Contains(gotAlerts[0].body, "运行构建并轮询") {
		t.Fatalf("unexpected relayed toast: %+v", gotAlerts[0])
	}

	// Verify LastToolAlert & lastShownToast metadata in trayRuntime.
	tr.mu.Lock()
	lastToast := tr.lastShownToast
	lastTool := tr.currentState.LastToolAlert
	tr.mu.Unlock()
	if lastTool == nil || lastTool.ToolName != "read_file" || lastTool.ConversationID != "conv-tray-alerts-1234" {
		t.Fatalf("expected LastToolAlert metadata, got %+v", lastTool)
	}
	// Note sink is backed directly into tr.toastSink without flushToasts HWND loop, so verify pending state's AlertMetadata instead.
	_ = lastToast

	// Repeated poll without new alerts must not replay.
	tr.refreshStatusOnce(true)
	if dup := sink.drain(); len(dup) != 0 {
		t.Fatalf("expected 0 duplicate toasts on repeat poll, got %+v", dup)
	}

	// State transition (OpTrip) must show exactly 1 TRIPPED toast (never duplicated with state-diff fallback).
	if rep := coord.HandleControl(ipc.Message{Op: ipc.OpTrip, Reason: "manual stop"}); !rep.OK {
		t.Fatalf("OpTrip failed: %+v", rep)
	}
	tr.refreshStatusOnce(true)
	tripToasts := sink.drain()
	if len(tripToasts) != 1 || !strings.Contains(tripToasts[0].title, "已全局熔断") {
		t.Fatalf("expected exactly 1 TRIPPED toast (no state-diff duplicate), got %+v", tripToasts)
	}
}

func TestBuildTrayMenuModelAlertPrefsSubmenuAndLabels(t *testing.T) {
	st := state.Default()
	st.PausedConversations["conv-full-12345678"] = state.PausedConversation{
		Reason:   "BUDGET_EXCEEDED",
		PausedAt: "2026-11-28T15:00:00Z",
		Label:    "[SampleProj] 构建检查 (#conv-ful)",
	}
	st.AlertPreferences = state.AlertPreferences{
		MuteBehaviorAlerts: true,
		IgnoredTools:       []string{"read_file"},
		IgnoredConversations: map[string]string{
			"conv-ig-1": "[WebApp] 启动预览 (#conv-ig-)",
		},
	}
	st.LastToolAlert = &state.ToolAlertSummary{
		ConversationID: "conv-recent-9999",
		Label:          "[Alpha] 等待任务 (#conv-rec)",
		ToolName:       "manage_task",
		Count:          10,
	}

	model := BuildTrayMenuModel(st, true, true, time.Now(), "", 0)

	// Paused submenu item uses human-readable Label.
	pausedSub := findMenuItem(t, model.Items, TrayItemSubmenu)
	if len(pausedSub.Children) != 1 || !strings.Contains(pausedSub.Children[0].Text, "[SampleProj] 构建检查") {
		t.Fatalf("expected paused submenu item with Label, got %+v", pausedSub.Children)
	}

	// Alert preferences submenu is present with muted + ignored counts.
	var alertSub TrayMenuItem
	for _, it := range model.Items {
		if it.Kind == TrayItemSubmenu && strings.Contains(it.Text, "提示与忽略设置") {
			alertSub = it
			break
		}
	}
	if !alertSub.Enabled || !strings.Contains(alertSub.Text, "已静音") || !strings.Contains(alertSub.Text, "已忽略 2 项") {
		t.Fatalf("unexpected alertSub title/enabled: %+v", alertSub)
	}

	// Toggle mute item checked.
	action, _, _ := resolveMenuCommand(model, cmdIDToggleMute)
	if action != "toggle_mute" {
		t.Fatalf("resolve cmdIDToggleMute = %q", action)
	}
	if !alertSub.Children[0].Checked {
		t.Fatalf("expected cmdIDToggleMute checked when MuteBehaviorAlerts=true")
	}

	// Ignore recent tool & conv resolve properly.
	action, _, target := resolveMenuCommand(model, cmdIDIgnoreLastTool)
	if action != "ignore_last_tool" || target != "manage_task" {
		t.Fatalf("resolve cmdIDIgnoreLastTool = (%q, %q)", action, target)
	}
	action, cid, target := resolveMenuCommand(model, cmdIDIgnoreLastConv)
	if action != "ignore_last_conv" || cid != "conv-recent-9999" || !strings.Contains(target, "Alpha") {
		t.Fatalf("resolve cmdIDIgnoreLastConv = (%q, %q, %q)", action, cid, target)
	}

	// Unignore tool & conv + clear_all resolve properly.
	action, _, target = resolveMenuCommand(model, cmdIDUnignoreToolBase)
	if action != "unignore_tool" || target != "read_file" {
		t.Fatalf("resolve cmdIDUnignoreToolBase = (%q, %q)", action, target)
	}
	action, cid, target = resolveMenuCommand(model, cmdIDUnignoreConvBase)
	if action != "unignore_conv" || cid != "conv-ig-1" || !strings.Contains(target, "WebApp") {
		t.Fatalf("resolve cmdIDUnignoreConvBase = (%q, %q, %q)", action, cid, target)
	}
	action, _, _ = resolveMenuCommand(model, cmdIDClearIgnores)
	if action != "clear_ignores" {
		t.Fatalf("resolve cmdIDClearIgnores = %q", action)
	}

	// Verify BehaviorGuard toggle item reflects OFF -> ON states cleanly.
	bgOffItem := findMenuItemByID(t, model.Items, cmdIDToggleBehaviorGuard)
	if bgOffItem.Checked || !strings.Contains(bgOffItem.Text, "已关闭") {
		t.Fatalf("expected unchecked OFF behavior guard menu item, got %+v", bgOffItem)
	}
	action, _, _ = resolveMenuCommand(model, cmdIDToggleBehaviorGuard)
	if action != "toggle_behavior_guard" {
		t.Fatalf("resolve cmdIDToggleBehaviorGuard = %q", action)
	}

	stOn := st
	stOn.BehaviorGuardActive = true
	modelOn := BuildTrayMenuModel(stOn, true, true, time.Now(), "", 0)
	if !strings.Contains(modelOn.SummaryLine2, "单任务保护: 开") {
		t.Fatalf("expected SummaryLine2 with 单任务保护: 开, got %q", modelOn.SummaryLine2)
	}
	bgOnItem := findMenuItemByID(t, modelOn.Items, cmdIDToggleBehaviorGuard)
	if !bgOnItem.Checked || !strings.Contains(bgOnItem.Text, "已开启") {
		t.Fatalf("expected checked ON behavior guard menu item, got %+v", bgOnItem)
	}
}
