package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/ipc"
	"github.com/murphylaw233/antigravity-watchdog/internal/procnet"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
	"github.com/murphylaw233/antigravity-watchdog/internal/wfp"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t0 time.Time) *fakeClock {
	return &fakeClock{now: t0.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t.UTC()
}

func (c *fakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

type wfpCall struct {
	op      string
	exePath string
	pids    []uint32
}

type mockWFP struct {
	mu          sync.Mutex
	active      bool
	exePath     string
	pids        []uint32
	killedCount int
	engageErr   error
	rebindErr   error
	disengageEr error
	calls       []wfpCall
}

var _ wfp.Gate = (*mockWFP)(nil)

func (m *mockWFP) Engage(exePath string, pids []uint32) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := append([]uint32(nil), pids...)
	m.calls = append(m.calls, wfpCall{op: "engage", exePath: exePath, pids: cp})
	if m.engageErr != nil {
		return 0, m.engageErr
	}
	m.active = true
	m.exePath = exePath
	m.pids = cp
	return m.killedCount, nil
}

func (m *mockWFP) RebindPIDs(exePath string, pids []uint32) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := append([]uint32(nil), pids...)
	m.calls = append(m.calls, wfpCall{op: "rebind", exePath: exePath, pids: cp})
	if m.rebindErr != nil {
		return 0, m.rebindErr
	}
	m.active = true
	m.exePath = exePath
	m.pids = cp
	return m.killedCount, nil
}

func (m *mockWFP) Disengage() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, wfpCall{op: "disengage"})
	if m.disengageEr != nil {
		return m.disengageEr
	}
	m.active = false
	m.exePath = ""
	m.pids = nil
	return nil
}

func (m *mockWFP) Active() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

func (m *mockWFP) Calls() []wfpCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]wfpCall, len(m.calls))
	copy(out, m.calls)
	return out
}

type mockProcNet struct {
	mu      sync.Mutex
	procs   []procnet.ServerProcess
	procErr error
	tcpByID map[uint32][]procnet.TCPEntry
	tcpErr  error
}

func (m *mockProcNet) FindLanguageServer(exeName string) ([]procnet.ServerProcess, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.procErr != nil {
		return nil, m.procErr
	}
	out := make([]procnet.ServerProcess, len(m.procs))
	copy(out, m.procs)
	return out, nil
}

func (m *mockProcNet) ListNonLoopbackTCP4(pid uint32) ([]procnet.TCPEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tcpErr != nil {
		return nil, m.tcpErr
	}
	src := m.tcpByID[pid]
	out := make([]procnet.TCPEntry, len(src))
	copy(out, src)
	return out, nil
}

func (m *mockProcNet) SetProcs(procs []procnet.ServerProcess) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.procs = append([]procnet.ServerProcess(nil), procs...)
}

func (m *mockProcNet) SetTCP(pid uint32, entries []procnet.TCPEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tcpByID == nil {
		m.tcpByID = make(map[uint32][]procnet.TCPEntry)
	}
	m.tcpByID[pid] = append([]procnet.TCPEntry(nil), entries...)
}

type toastMsg struct {
	level string
	title string
	body  string
}

type mockNotifier struct {
	mu     sync.Mutex
	toasts []toastMsg
}

func (n *mockNotifier) NotifyToast(level, title, body string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.toasts = append(n.toasts, toastMsg{level: level, title: title, body: body})
}

func (n *mockNotifier) Toasts() []toastMsg {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]toastMsg, len(n.toasts))
	copy(out, n.toasts)
	return out
}

type mockProbeRunner struct {
	mu        sync.Mutex
	reachable bool
	errText   string
	calls     int
	fn        func(callIdx int) (bool, string)
}

func (p *mockProbeRunner) Check(ctx context.Context) (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.fn != nil {
		return p.fn(p.calls)
	}
	return p.reachable, p.errText
}

func (p *mockProbeRunner) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func newTestConfig(geminiRoot string) config.Config {
	cfg := config.Default("", "")
	cfg.GeminiRoot = geminiRoot
	cfg.BehaviorGuard.Enabled = true
	return cfg
}

func appendTranscriptLine(t *testing.T, path string, obj map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir transcript dir: %v", err)
	}
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal transcript line: %v", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
}

func findOnlyIncident(t *testing.T, dataDir string) (string, state.Incident) {
	t.Helper()
	incDir := filepath.Join(dataDir, "incidents")
	entries, err := os.ReadDir(incDir)
	if err != nil {
		t.Fatalf("read incidents dir %q: %v", incDir, err)
	}
	var jsonFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			jsonFiles = append(jsonFiles, filepath.Join(incDir, e.Name()))
		}
	}
	if len(jsonFiles) != 1 {
		t.Fatalf("expected 1 incident file in %q, got %d (%v)", incDir, len(jsonFiles), jsonFiles)
	}
	raw, err := os.ReadFile(jsonFiles[0])
	if err != nil {
		t.Fatalf("read incident %q: %v", jsonFiles[0], err)
	}
	var inc state.Incident
	if err := json.Unmarshal(raw, &inc); err != nil {
		t.Fatalf("unmarshal incident %q: %v", jsonFiles[0], err)
	}
	return jsonFiles[0], inc
}

func TestCoordinatorStage1ThenStage2Escalation(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)

	t.Run("escalates_to_wfp_at_2s_when_in_flight_remains_and_rebinds_pid", func(t *testing.T) {
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "data")
		geminiRoot := filepath.Join(tmp, "gemini")
		transcriptPath := filepath.Join(geminiRoot, "antigravity", "brain", "conv-1", ".system_generated", "logs", "transcript.jsonl")

		clk := newFakeClock(t0)
		wfpMock := &mockWFP{killedCount: 3}
		procMock := &mockProcNet{
			procs: []procnet.ServerProcess{
				{PID: 4242, ExePath: `C:\Users\alice\AppData\Local\Programs\Antigravity\language_server.exe`, ParentPID: 1000},
			},
		}
		notifier := &mockNotifier{}
		probeMock := &mockProbeRunner{reachable: true}

		coord, err := NewCoordinator(newTestConfig(geminiRoot), dataDir, CoordinatorDeps{
			WFP:      wfpMock,
			ProcNet:  procMock,
			Probe:    probeMock,
			Notifier: notifier,
			NowFn:    clk.Now,
			BootTime: t0,
		})
		if err != nil {
			t.Fatalf("NewCoordinator failed: %v", err)
		}

		// Enter IN_FLIGHT via PreInvocation.
		reply := coord.HandleHookEvent(ipc.Message{
			Op: ipc.OpHookEvent,
			Hook: &ipc.HookPayload{
				HookEventName:  "PreInvocation",
				ConversationID: "conv-1",
				TranscriptPath: transcriptPath,
				InvocationNum:  1,
			},
		})
		if !reply.OK || reply.Decision != ipc.DecisionAllow {
			t.Fatalf("PreInvocation reply = %+v, want OK + allow", reply)
		}

		// Fault 1: attempt 1 at t0+1s -> DEGRADED.
		appendTranscriptLine(t, transcriptPath, map[string]any{
			"step_index": 3,
			"source":     "SYSTEM",
			"type":       "ERROR_MESSAGE",
			"created_at": t0.Add(1 * time.Second).Format(time.RFC3339),
			"error":      "API error (attempt 1): UNAVAILABLE (code 503)",
		})
		coord.Tick(clk.Advance(1 * time.Second))
		if snap := coord.StateSnapshot(); snap.GlobalState != state.StateDegraded {
			t.Fatalf("after fault 1 state = %s, want DEGRADED", snap.GlobalState)
		}

		// Fault 2: attempt 2 at t0+7s -> TRIPPED (Stage 1 immediate, Stage 2 delayed 2s).
		appendTranscriptLine(t, transcriptPath, map[string]any{
			"step_index": 4,
			"source":     "SYSTEM",
			"type":       "ERROR_MESSAGE",
			"created_at": t0.Add(7 * time.Second).Format(time.RFC3339),
			"error":      "API error (attempt 2): UNAVAILABLE (code 503)",
		})
		tripAt := clk.Advance(6 * time.Second)
		coord.Tick(tripAt)

		// Stage 1 checks at T+0.
		if wfpMock.Active() {
			t.Fatal("WFP must NOT be engaged at T+0 for automatic trip")
		}
		if len(wfpMock.Calls()) != 0 {
			t.Fatalf("expected 0 WFP calls at T+0, got %+v", wfpMock.Calls())
		}
		persisted, err := state.Load(filepath.Join(dataDir, "state.json"))
		if err != nil {
			t.Fatalf("load persisted state.json: %v", err)
		}
		if persisted.GlobalState != state.StateTripped || persisted.WFPGateActive {
			t.Fatalf("Stage 1 state.json = %+v, want TRIPPED with wfp_gate_active=false", persisted)
		}
		_, inc := findOnlyIncident(t, dataDir)
		if !inc.ActionsTaken.Stage1HookLatched || inc.ActionsTaken.Stage2WFPEnabled {
			t.Fatalf("Stage 1 incident actions = %+v, want stage1=true, stage2=false", inc.ActionsTaken)
		}
		if len(inc.AffectedConversations) != 1 || inc.AffectedConversations[0].ConversationID != "conv-1" || inc.AffectedConversations[0].LastStepIndex != 4 {
			t.Fatalf("incident affected_conversations = %+v, want conv-1 at step 4", inc.AffectedConversations)
		}

		// At T+1s: still inside 2s escalation window -> WFP not engaged yet.
		coord.Tick(clk.Advance(1 * time.Second))
		if wfpMock.Active() {
			t.Fatal("WFP must NOT engage at T+1s before 2s delay elapses")
		}

		// At T+2s: IN_FLIGHT is still > 0 -> Stage 2 WFP engages automatically.
		coord.Tick(clk.Advance(1 * time.Second))
		if !wfpMock.Active() {
			t.Fatal("expected WFP to be engaged at T+2s while conv-1 remains IN_FLIGHT")
		}
		calls := wfpMock.Calls()
		if len(calls) != 1 || calls[0].op != "engage" || len(calls[0].pids) != 1 || calls[0].pids[0] != 4242 {
			t.Fatalf("WFP calls at T+2s = %+v, want single engage for PID 4242", calls)
		}

		persisted2, err := state.Load(filepath.Join(dataDir, "state.json"))
		if err != nil {
			t.Fatalf("reload state.json after Stage 2: %v", err)
		}
		if !persisted2.WFPGateActive {
			t.Fatal("expected state.json wfp_gate_active=true after Stage 2 escalation")
		}
		_, inc2 := findOnlyIncident(t, dataDir)
		if !inc2.ActionsTaken.Stage2WFPEnabled || inc2.ActionsTaken.DisconnectedTCPCount != 3 {
			t.Fatalf("updated incident actions = %+v, want stage2=true disconnected=3", inc2.ActionsTaken)
		}

		// Subsequent PreInvocation must be terminated cleanly.
		termReply := coord.HandleHookEvent(ipc.Message{
			Op: ipc.OpHookEvent,
			Hook: &ipc.HookPayload{
				HookEventName:  "PreInvocation",
				ConversationID: "conv-2",
				InvocationNum:  0,
			},
		})
		if termReply.Decision != ipc.DecisionTerminate || termReply.TripID == "" {
			t.Fatalf("new PreInvocation while TRIPPED = %+v, want DecisionTerminate with TripID", termReply)
		}

		// Simulate language_server.exe restart to a new PID while WFP is active -> triggers RebindPIDs.
		procMock.SetProcs([]procnet.ServerProcess{
			{PID: 9001, ExePath: `C:\Users\alice\AppData\Local\Programs\Antigravity\language_server.exe`, ParentPID: 1000},
		})
		coord.Tick(clk.Advance(3 * time.Second))
		calls = wfpMock.Calls()
		if len(calls) != 2 || calls[1].op != "rebind" || len(calls[1].pids) != 1 || calls[1].pids[0] != 9001 {
			t.Fatalf("expected RebindPIDs for new PID 9001, got calls = %+v", calls)
		}
	})

	t.Run("skips_stage2_wfp_if_in_flight_clears_before_2s", func(t *testing.T) {
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "data")
		geminiRoot := filepath.Join(tmp, "gemini")
		transcriptPath := filepath.Join(geminiRoot, "antigravity", "brain", "conv-fast", ".system_generated", "logs", "transcript.jsonl")

		clk := newFakeClock(t0)
		wfpMock := &mockWFP{}
		procMock := &mockProcNet{
			procs: []procnet.ServerProcess{
				{PID: 4242, ExePath: `C:\Antigravity\language_server.exe`, ParentPID: 1000},
			},
		}
		coord, err := NewCoordinator(newTestConfig(geminiRoot), dataDir, CoordinatorDeps{
			WFP:      wfpMock,
			ProcNet:  procMock,
			Probe:    &mockProbeRunner{reachable: true},
			Notifier: &mockNotifier{},
			NowFn:    clk.Now,
			BootTime: t0,
		})
		if err != nil {
			t.Fatalf("NewCoordinator failed: %v", err)
		}

		coord.HandleHookEvent(ipc.Message{
			Op: ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-fast", TranscriptPath: transcriptPath},
		})
		appendTranscriptLine(t, transcriptPath, map[string]any{
			"step_index": 1, "source": "SYSTEM", "type": "ERROR_MESSAGE",
			"created_at": t0.Add(1 * time.Second).Format(time.RFC3339),
			"error":      "API error (attempt 1): UNAVAILABLE",
		})
		coord.Tick(clk.Advance(1 * time.Second))
		appendTranscriptLine(t, transcriptPath, map[string]any{
			"step_index": 2, "source": "SYSTEM", "type": "ERROR_MESSAGE",
			"created_at": t0.Add(4 * time.Second).Format(time.RFC3339),
			"error":      "API error (attempt 2): UNAVAILABLE",
		})
		coord.Tick(clk.Advance(3 * time.Second))

		// Stop arrives at T+1s before 2s deadline.
		clk.Advance(1 * time.Second)
		coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "Stop", ConversationID: "conv-fast"},
		})

		coord.Tick(clk.Advance(2 * time.Second))
		if wfpMock.Active() || len(wfpMock.Calls()) != 0 {
			t.Fatalf("expected WFP NOT to engage after IN_FLIGHT cleared, calls=%+v", wfpMock.Calls())
		}
	})
}

func TestCoordinatorManualEmergencyStopImmediateWFP(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 11, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	clk := newFakeClock(t0)
	wfpMock := &mockWFP{killedCount: 2}
	procMock := &mockProcNet{
		procs: []procnet.ServerProcess{
			{PID: 5511, ExePath: `C:\Program Files\Antigravity\language_server.exe`, ParentPID: 100},
		},
	}
	notifier := &mockNotifier{}

	coord, err := NewCoordinator(newTestConfig(filepath.Join(tmp, "gemini")), dataDir, CoordinatorDeps{
		WFP:      wfpMock,
		ProcNet:  procMock,
		Probe:    &mockProbeRunner{reachable: true},
		Notifier: notifier,
		NowFn:    clk.Now,
		BootTime: t0,
	})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	reply := coord.HandleControl(ipc.Message{
		Op:     ipc.OpTrip,
		Reason: "user clicked emergency stop",
	})
	if !reply.OK || reply.State == nil {
		t.Fatalf("OpTrip reply = %+v, want OK with State", reply)
	}
	if !wfpMock.Active() {
		t.Fatal("manual emergency stop must engage WFP immediately at 0s delay")
	}
	calls := wfpMock.Calls()
	if len(calls) != 1 || calls[0].op != "engage" {
		t.Fatalf("expected immediate engage call, got %+v", calls)
	}
	if reply.State.GlobalState != state.StateTripped || reply.State.TripCategory != CategoryManualEmergency || !reply.State.WFPGateActive {
		t.Fatalf("OpTrip state = %+v, want TRIPPED MANUAL_EMERGENCY wfp_gate_active=true", reply.State)
	}

	persisted, err := state.Load(filepath.Join(dataDir, "state.json"))
	if err != nil {
		t.Fatalf("load state.json: %v", err)
	}
	if persisted.TripCategory != CategoryManualEmergency || !persisted.WFPGateActive {
		t.Fatalf("persisted state = %+v", persisted)
	}
	_, inc := findOnlyIncident(t, dataDir)
	if inc.Category != CategoryManualEmergency || !inc.ActionsTaken.Stage2WFPEnabled || inc.ActionsTaken.DisconnectedTCPCount != 2 {
		t.Fatalf("incident = %+v", inc)
	}

	// PreToolUse must be denied immediately while TRIPPED.
	toolReply := coord.HandleHookEvent(ipc.Message{
		Op: ipc.OpHookEvent,
		Hook: &ipc.HookPayload{
			HookEventName:  "PreToolUse",
			ConversationID: "conv-x",
			ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "a.go"}},
		},
	})
	if toolReply.Decision != ipc.DecisionDeny {
		t.Fatalf("PreToolUse while TRIPPED = %+v, want deny", toolReply)
	}
}

func TestCoordinatorBootWhileTrippedNoAutoWFP(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	incDir := filepath.Join(dataDir, "incidents")

	// Pre-seed state.json as TRIPPED (simulating service restart after crash with wfp_gate_active=true on disk).
	tripID := "trip-20261124T115500Z-0009"
	seedState := state.State{
		SchemaVersion: state.CurrentSchemaVersion,
		GlobalState:   state.StateTripped,
		WFPGateActive: true,
		TripID:        tripID,
		TripCategory:  CategoryNetworkConsecutive,
		TripReason:    "3 consecutive network faults",
		TrippedAt:     "2026-11-24T11:55:00Z",
		UpdatedAt:     "2026-11-24T11:55:00Z",
	}
	if err := state.SaveAtomic(filepath.Join(dataDir, "state.json"), seedState); err != nil {
		t.Fatalf("seed state.json: %v", err)
	}
	incPath, err := state.WriteIncident(incDir, state.Incident{
		TripID:        tripID,
		StartedAt:     "2026-11-24T11:50:00Z",
		TrippedAt:     "2026-11-24T11:55:00Z",
		DurationSec:   300,
		Category:      CategoryNetworkConsecutive,
		TriggerReason: "3 consecutive network faults",
		ActionsTaken:  state.IncidentActions{Stage1HookLatched: true, Stage2WFPEnabled: true},
	})
	if err != nil {
		t.Fatalf("seed incident: %v", err)
	}

	clk := newFakeClock(t0)
	wfpMock := &mockWFP{}
	procMock := &mockProcNet{
		procs: []procnet.ServerProcess{{PID: 777, ExePath: `C:\Antigravity\language_server.exe`, ParentPID: 1}},
	}
	notifier := &mockNotifier{}

	coord, err := NewCoordinator(newTestConfig(filepath.Join(tmp, "gemini")), dataDir, CoordinatorDeps{
		WFP:      wfpMock,
		ProcNet:  procMock,
		Probe:    &mockProbeRunner{reachable: true},
		Notifier: notifier,
		NowFn:    clk.Now,
		BootTime: t0,
	})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	// Must keep Stage 1 TRIPPED latch, must NOT engage WFP automatically on boot.
	if wfpMock.Active() || len(wfpMock.Calls()) != 0 {
		t.Fatalf("cold-start while TRIPPED must NOT engage WFP, calls=%+v", wfpMock.Calls())
	}
	snap := coord.StateSnapshot()
	if snap.GlobalState != state.StateTripped || snap.WFPGateActive || snap.TripID != tripID {
		t.Fatalf("booted snapshot = %+v, want TRIPPED with WFPGateActive=false and preserved TripID", snap)
	}

	// Advancing ticks with healthy probes must NEVER auto-unlock.
	coord.HandleProbeReport(ipc.ProbeReport{Reachable: true})
	coord.Tick(clk.Advance(5 * time.Minute))
	if coord.StateSnapshot().GlobalState != state.StateTripped {
		t.Fatal("TRIPPED latch must never auto-unlock on healthy probe or ticks")
	}

	// PreInvocation remains blocked before unlock.
	blocked := coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-blocked"},
	})
	if blocked.Decision != ipc.DecisionTerminate {
		t.Fatalf("PreInvocation before unlock = %+v, want terminate", blocked)
	}

	// Explicit OpUnlock clears TRIPPED, disengages WFP, backfills incident, writes audit log, and toasts.
	unlockReply := coord.HandleControl(ipc.Message{
		Op:     ipc.OpUnlock,
		Reason: "alice (tray)",
	})
	if !unlockReply.OK || unlockReply.State == nil || unlockReply.State.GlobalState != state.StateNormal {
		t.Fatalf("OpUnlock reply = %+v, want OK + NORMAL", unlockReply)
	}

	rawInc, err := os.ReadFile(incPath)
	if err != nil {
		t.Fatalf("read incident after unlock: %v", err)
	}
	var unlockedInc state.Incident
	if err := json.Unmarshal(rawInc, &unlockedInc); err != nil {
		t.Fatalf("parse unlocked incident: %v", err)
	}
	if unlockedInc.UnlockedAt == "" || unlockedInc.UnlockActor != "alice (tray)" {
		t.Fatalf("incident unlock fields not backfilled: %+v", unlockedInc)
	}

	logBytes, err := os.ReadFile(filepath.Join(dataDir, "logs", "watchdog.log"))
	if err != nil || !strings.Contains(string(logBytes), "UNLOCK") {
		t.Fatalf("expected UNLOCK audit log in watchdog.log, err=%v content=%q", err, string(logBytes))
	}

	foundUnlockToast := false
	for _, ts := range notifier.Toasts() {
		if strings.Contains(ts.body, "Watchdog 已手动解锁，可重新在 Antigravity 中发起任务") {
			foundUnlockToast = true
		}
	}
	if !foundUnlockToast {
		t.Fatalf("missing expected unlock toast in %+v", notifier.Toasts())
	}

	// New PreInvocation is allowed after unlock.
	allowed := coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-new"},
	})
	if allowed.Decision != ipc.DecisionAllow {
		t.Fatalf("PreInvocation after unlock = %+v, want allow", allowed)
	}
}

func TestCoordinatorProbeFallbackWithoutDoubleCount(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 13, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	clk := newFakeClock(t0)
	wfpMock := &mockWFP{}
	procMock := &mockProcNet{
		procs: []procnet.ServerProcess{{PID: 888, ExePath: `C:\Antigravity\language_server.exe`, ParentPID: 1}},
	}
	probeMock := &mockProbeRunner{reachable: false, errText: "fallback dial tcp timeout"}

	coord, err := NewCoordinator(newTestConfig(filepath.Join(tmp, "gemini")), dataDir, CoordinatorDeps{
		WFP:      wfpMock,
		ProcNet:  procMock,
		Probe:    probeMock,
		Notifier: &mockNotifier{},
		NowFn:    clk.Now,
		BootTime: t0,
	})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	// Start an IN_FLIGHT conversation so probe faults are gated open.
	coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-probe"},
	})

	// Tray reports failure #1 at t0 -> PROBE_EDGE_FAIL -> DEGRADED (MUST NOT trip).
	coord.HandleProbeReport(ipc.ProbeReport{
		Reachable:    false,
		ErrorSummary: "tray TLS timeout",
		Source:       "tray",
	})
	if snap := coord.StateSnapshot(); snap.GlobalState != state.StateDegraded {
		t.Fatalf("after 1 tray probe fail state = %s, want DEGRADED", snap.GlobalState)
	}

	// Tray goes silent. At t0+8s, Tray is not stale yet (8s <= 16s).
	coord.Tick(clk.Advance(8 * time.Second))
	if probeMock.Calls() != 0 {
		t.Fatalf("expected 0 fallback probe calls at +8s while Tray freshness grace active, got %d", probeMock.Calls())
	}

	// At t0+17s (> 16s stale threshold): Service fallback probes (fail #2 on same Tracker).
	// Must NOT re-emit PROBE_EDGE_FAIL or double-count as a 2nd fault!
	coord.Tick(clk.Advance(9 * time.Second))
	if probeMock.Calls() != 1 {
		t.Fatalf("expected 1 fallback probe call at +17s, got %d", probeMock.Calls())
	}
	if snap := coord.StateSnapshot(); snap.GlobalState != state.StateDegraded {
		t.Fatalf("after handoff fail #2 state = %s, want DEGRADED (must not double-count)", snap.GlobalState)
	}

	// At t0+25s (+8s active interval): Service fallback probes (fail #3 on same Tracker) -> PROBE_SUSTAINED_FAIL -> TRIPPED!
	coord.Tick(clk.Advance(8 * time.Second))
	if probeMock.Calls() != 2 {
		t.Fatalf("expected 2 fallback probe calls at +25s, got %d", probeMock.Calls())
	}
	if snap := coord.StateSnapshot(); snap.GlobalState != state.StateTripped {
		t.Fatalf("after sustained fail #3 state = %s, want TRIPPED", snap.GlobalState)
	}

	// Unlock while upstream is still down: probe.Tracker must be re-armed cleanly.
	if reply := coord.HandleControl(ipc.Message{Op: ipc.OpUnlock, Reason: "test"}); !reply.OK {
		t.Fatalf("unlock failed: %+v", reply)
	}
	coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-probe-2"},
	})
	coord.Tick(clk.Advance(8 * time.Second))
	if snap := coord.StateSnapshot(); snap.GlobalState != state.StateDegraded {
		t.Fatalf("re-armed tracker after unlock should enter DEGRADED on new probe fail, got %s", snap.GlobalState)
	}
}

func TestCoordinatorInFlightLeaseTTLAndSilentStall(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)

	t.Run("orphaned_in_flight_reclaimed_at_600s_and_post_invocation_renews_lease", func(t *testing.T) {
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "data")
		clk := newFakeClock(t0)

		coord, err := NewCoordinator(newTestConfig(filepath.Join(tmp, "gemini")), dataDir, CoordinatorDeps{
			WFP:      &mockWFP{},
			ProcNet:  &mockProcNet{},
			Probe:    &mockProbeRunner{reachable: true},
			Notifier: &mockNotifier{},
			NowFn:    clk.Now,
			BootTime: t0,
		})
		if err != nil {
			t.Fatalf("NewCoordinator failed: %v", err)
		}

		coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-orphan"},
		})
		coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-renewed"},
		})

		// At +300s, conv-renewed gets PostInvocation (renews lease), conv-orphan stays silent.
		clk.Advance(300 * time.Second)
		coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PostInvocation", ConversationID: "conv-renewed"},
		})

		// At +599s: both still in flight.
		coord.Tick(clk.Advance(299 * time.Second))
		if snap := coord.StateSnapshot(); len(snap.InFlightConversations) != 2 {
			t.Fatalf("at +599s expected 2 in-flight, got %+v", snap.InFlightConversations)
		}

		// At +600s: conv-orphan reclaimed, conv-renewed still kept (only 300s since PostInvocation).
		coord.Tick(clk.Advance(1 * time.Second))
		snap := coord.StateSnapshot()
		if _, ok := snap.InFlightConversations["conv-orphan"]; ok {
			t.Fatalf("conv-orphan should be reclaimed at 600s, got %+v", snap.InFlightConversations)
		}
		if _, ok := snap.InFlightConversations["conv-renewed"]; !ok {
			t.Fatalf("conv-renewed should still be active due to PostInvocation renewal, got %+v", snap.InFlightConversations)
		}

		logBytes, err := os.ReadFile(filepath.Join(dataDir, "logs", "watchdog.log"))
		if err != nil || !strings.Contains(string(logBytes), "conv-orphan") {
			t.Fatalf("expected TTL reclamation log for conv-orphan, err=%v log=%q", err, string(logBytes))
		}
	})

	t.Run("silent_stall_over_90s_with_failing_probe_emits_procnet_fault_once", func(t *testing.T) {
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "data")
		clk := newFakeClock(t0)

		coord, err := NewCoordinator(newTestConfig(filepath.Join(tmp, "gemini")), dataDir, CoordinatorDeps{
			WFP:      &mockWFP{},
			ProcNet:  &mockProcNet{},
			Probe:    &mockProbeRunner{reachable: false, errText: "connect failed"},
			Notifier: &mockNotifier{},
			NowFn:    clk.Now,
			BootTime: t0,
		})
		if err != nil {
			t.Fatalf("NewCoordinator failed: %v", err)
		}

		coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-stall"},
		})

		// Keep Tray probe fresh & healthy up to +70s so fallback does not fire,
		// then report 2 failing Tray probes at +78s and +86s (< 3 sustained threshold,
		// and +78s is >=10s before +91s so ChannelProcNet is outside the 10s coalesce window).
		coord.HandleProbeReport(ipc.ProbeReport{Reachable: true})
		for i := 0; i < 5; i++ {
			clk.Advance(14 * time.Second) // +14s, +28s, +42s, +56s, +70s
			coord.HandleProbeReport(ipc.ProbeReport{Reachable: true})
			coord.Tick(clk.Now())
		}

		clk.Advance(8 * time.Second) // +78s
		coord.HandleProbeReport(ipc.ProbeReport{Reachable: false, ErrorSummary: "upstream unreachable"})
		if coord.StateSnapshot().GlobalState != state.StateDegraded {
			t.Fatalf("want DEGRADED after edge fail, got %s", coord.StateSnapshot().GlobalState)
		}

		clk.Advance(8 * time.Second) // +86s
		coord.HandleProbeReport(ipc.ProbeReport{Reachable: false, ErrorSummary: "still unreachable"})
		coord.Tick(clk.Now())
		if coord.StateSnapshot().GlobalState != state.StateDegraded {
			t.Fatalf("before 90s silence should remain DEGRADED, got %s", coord.StateSnapshot().GlobalState)
		}

		// Cross 90s threshold (+91s): Channel 4 synthesizes ChannelProcNet fault -> short window (2 in 120s) -> TRIPPED!
		coord.Tick(clk.Advance(5 * time.Second))
		snap := coord.StateSnapshot()
		if snap.GlobalState != state.StateTripped {
			t.Fatalf("at +91s silent stall with failing probe expected TRIPPED, got %s", snap.GlobalState)
		}
		hasProcNet := false
		for _, f := range snap.RecentFaults {
			if f.Source == string(ChannelProcNet) {
				hasProcNet = true
			}
		}
		if !hasProcNet {
			t.Fatalf("expected %s in recent_faults, got %+v", ChannelProcNet, snap.RecentFaults)
		}
	})

	t.Run("silent_stall_over_90s_filters_to_port_443_churn_only", func(t *testing.T) {
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "data")
		clk := newFakeClock(t0)
		procMock := &mockProcNet{
			procs: []procnet.ServerProcess{{PID: 333, ExePath: `C:\Antigravity\language_server.exe`, ParentPID: 1}},
		}
		// 5 non-443 sockets on port 8080 must NOT trigger port-443 churn.
		procMock.SetTCP(333, []procnet.TCPEntry{
			{LocalPort: 50001, RemoteAddr: 0x08080808, RemotePort: 8080, State: procnet.TCPStateEstab, OwningPID: 333},
			{LocalPort: 50002, RemoteAddr: 0x08080808, RemotePort: 8080, State: procnet.TCPStateEstab, OwningPID: 333},
			{LocalPort: 50003, RemoteAddr: 0x08080808, RemotePort: 8080, State: procnet.TCPStateEstab, OwningPID: 333},
			{LocalPort: 50004, RemoteAddr: 0x08080808, RemotePort: 8080, State: procnet.TCPStateEstab, OwningPID: 333},
			{LocalPort: 50005, RemoteAddr: 0x08080808, RemotePort: 8080, State: procnet.TCPStateEstab, OwningPID: 333},
		})

		coord, err := NewCoordinator(newTestConfig(filepath.Join(tmp, "gemini")), dataDir, CoordinatorDeps{
			WFP:      &mockWFP{},
			ProcNet:  procMock,
			Probe:    &mockProbeRunner{reachable: true},
			Notifier: &mockNotifier{},
			NowFn:    clk.Now,
			BootTime: t0,
		})
		if err != nil {
			t.Fatalf("NewCoordinator failed: %v", err)
		}

		coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-churn"},
		})

		// Silent for 92s with only port 8080 sockets -> stays NORMAL.
		coord.Tick(clk.Advance(92 * time.Second))
		if snap := coord.StateSnapshot(); snap.GlobalState != state.StateNormal {
			t.Fatalf("non-443 sockets must not trigger churn fault, got %s", snap.GlobalState)
		}

		// Now add 4 distinct :443 sockets -> Channel 4 emits ChannelProcNet once -> DEGRADED.
		procMock.SetTCP(333, []procnet.TCPEntry{
			{LocalPort: 60001, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 333},
			{LocalPort: 60002, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 333},
			{LocalPort: 60003, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 333},
			{LocalPort: 60004, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 333},
		})
		coord.Tick(clk.Advance(4 * time.Second))
		snap := coord.StateSnapshot()
		if snap.GlobalState != state.StateDegraded || len(snap.RecentFaults) != 1 || snap.RecentFaults[0].Source != string(ChannelProcNet) {
			t.Fatalf("expected 1 ChannelProcNet fault entering DEGRADED, got state=%s faults=%+v", snap.GlobalState, snap.RecentFaults)
		}

		// Another tick 12s later within the same silent episode must NOT spam a duplicate ChannelProcNet fault.
		coord.Tick(clk.Advance(12 * time.Second))
		if snap2 := coord.StateSnapshot(); snap2.GlobalState != state.StateDegraded {
			t.Fatalf("same silent episode should not re-emit ChannelProcNet, got %s", snap2.GlobalState)
		}
	})
}

func TestCoordinatorColdStartIgnoresPreBootTranscriptFaults(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 15, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	geminiRoot := filepath.Join(tmp, "gemini")

	// Pre-existing transcript in brain root with historical FATAL_AUTH and NETWORK_FAULT.
	histPath := filepath.Join(geminiRoot, "antigravity", "brain", "conv-old", ".system_generated", "logs", "transcript.jsonl")
	appendTranscriptLine(t, histPath, map[string]any{
		"step_index": 7,
		"source":     "SYSTEM",
		"type":       "ERROR_MESSAGE",
		"created_at": t0.Add(-1 * time.Hour).Format(time.RFC3339),
		"error":      "UNAUTHENTICATED (code 401): old session expired",
	})

	// Also an unregistered path with a pre-boot timestamp to test BootTime guard upon later registration.
	latePath := filepath.Join(tmp, "external", "late_transcript.jsonl")
	appendTranscriptLine(t, latePath, map[string]any{
		"step_index": 2,
		"source":     "SYSTEM",
		"type":       "ERROR_MESSAGE",
		"created_at": t0.Add(-10 * time.Minute).Format(time.RFC3339),
		"error":      "RESOURCE_EXHAUSTED (code 429): historical quota",
	})

	clk := newFakeClock(t0)
	coord, err := NewCoordinator(newTestConfig(geminiRoot), dataDir, CoordinatorDeps{
		WFP:      &mockWFP{},
		ProcNet:  &mockProcNet{},
		Probe:    &mockProbeRunner{reachable: true},
		Notifier: &mockNotifier{},
		NowFn:    clk.Now,
		BootTime: t0,
	})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	coord.Tick(clk.Advance(1 * time.Second))
	if snap := coord.StateSnapshot(); snap.GlobalState != state.StateNormal {
		t.Fatalf("historical transcript errors must NOT trip on startup, got %+v", snap)
	}

	// Register latePath via PreInvocation and verify historical pre-boot line is still ignored.
	coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-late", TranscriptPath: latePath},
	})
	coord.Tick(clk.Advance(1 * time.Second))
	if snap := coord.StateSnapshot(); snap.GlobalState != state.StateNormal {
		t.Fatalf("pre-boot line in newly discovered file must be ignored, got %+v", snap)
	}

	// Non-network tool error and self-watchdog message must NOT affect NetworkBreaker.
	appendTranscriptLine(t, latePath, map[string]any{
		"step_index": 3,
		"source":     "MODEL",
		"type":       "GENERIC",
		"status":     "ERROR",
		"created_at": clk.Now().Format(time.RFC3339),
		"content":    "exit status 1",
	})
	appendTranscriptLine(t, latePath, map[string]any{
		"step_index": 4,
		"source":     "SYSTEM_SDK",
		"type":       "ERROR_MESSAGE",
		"created_at": clk.Now().Format(time.RFC3339),
		"error":      "[Watchdog 已熔断] simulated injected error",
	})
	coord.Tick(clk.Advance(1 * time.Second))
	if snap := coord.StateSnapshot(); snap.GlobalState != state.StateNormal {
		t.Fatalf("non-network/self-watchdog events must keep NORMAL, got %+v", snap)
	}
}

func TestCoordinatorBehaviorGuardAndResumeConversation(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 16, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cfg := newTestConfig(filepath.Join(tmp, "gemini"))
	cfg.BehaviorGuard.BudgetMaxInvocations = 4

	clk := newFakeClock(t0)
	wfpMock := &mockWFP{}
	notifier := &mockNotifier{}

	coord, err := NewCoordinator(cfg, dataDir, CoordinatorDeps{
		WFP:      wfpMock,
		ProcNet:  &mockProcNet{},
		Probe:    &mockProbeRunner{reachable: true},
		Notifier: notifier,
		NowFn:    clk.Now,
		BootTime: t0,
	})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	// Invocation 1 allowed, test repeat tool -> force_ask on 10th identical call (calls 1..9 allow).
	r1 := coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-beh", InvocationNum: 1},
	})
	if r1.Decision != ipc.DecisionAllow {
		t.Fatalf("invocation 1 = %+v, want allow", r1)
	}
	for i := 1; i <= 10; i++ {
		clk.Advance(5 * time.Second)
		tr := coord.HandleHookEvent(ipc.Message{
			Op: ipc.OpHookEvent,
			Hook: &ipc.HookPayload{
				HookEventName:  "PreToolUse",
				ConversationID: "conv-beh",
				ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "foo.go"}},
			},
		})
		if i < 10 && tr.Decision != ipc.DecisionAllow {
			t.Fatalf("tool call #%d = %+v, want allow", i, tr)
		}
		if i == 10 && tr.Decision != ipc.DecisionForceAsk {
			t.Fatalf("tool call #10 = %+v, want force_ask", tr)
		}
	}
	coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "Stop", ConversationID: "conv-beh"},
	})

	// Invocations 2 and 3 allowed; invocation 4 hits BudgetMaxInvocations=4 -> pauses ONLY conv-beh.
	for _, inv := range []int{2, 3} {
		r := coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-beh", InvocationNum: inv},
		})
		if r.Decision != ipc.DecisionAllow {
			t.Fatalf("invocation %d = %+v, want allow", inv, r)
		}
		coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "Stop", ConversationID: "conv-beh"},
		})
	}
	r4 := coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-beh", InvocationNum: 4},
	})
	if r4.Decision != ipc.DecisionTerminate {
		t.Fatalf("invocation 4 exceeding budget = %+v, want terminate", r4)
	}
	if wfpMock.Active() || len(wfpMock.Calls()) != 0 {
		t.Fatalf("Domain C pause must NEVER engage WFP, calls=%+v", wfpMock.Calls())
	}
	snap := coord.StateSnapshot()
	if snap.GlobalState != state.StateNormal {
		t.Fatalf("Domain C pause must keep GlobalState=NORMAL, got %s", snap.GlobalState)
	}
	if _, paused := snap.PausedConversations["conv-beh"]; !paused {
		t.Fatalf("expected conv-beh in PausedConversations, got %+v", snap.PausedConversations)
	}

	// PreToolUse while paused must return deny.
	deniedTool := coord.HandleHookEvent(ipc.Message{
		Op: ipc.OpHookEvent,
		Hook: &ipc.HookPayload{
			HookEventName:  "PreToolUse",
			ConversationID: "conv-beh",
			ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "bar.go"}},
		},
	})
	if deniedTool.Decision != ipc.DecisionDeny {
		t.Fatalf("PreToolUse while paused = %+v, want deny", deniedTool)
	}

	// Unrelated conversation must still be allowed!
	rOther := coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-other", InvocationNum: 1},
	})
	if rOther.Decision != ipc.DecisionAllow {
		t.Fatalf("unrelated conversation = %+v, want allow", rOther)
	}

	// OpResumeConversation with GrantExtraBudget=true (+50% of 4 = +2 -> limit 6).
	res := coord.HandleControl(ipc.Message{
		Op:               ipc.OpResumeConversation,
		ConversationID:   "conv-beh",
		GrantExtraBudget: true,
	})
	if !res.OK || res.State == nil {
		t.Fatalf("OpResumeConversation = %+v", res)
	}
	if _, stillPaused := res.State.PausedConversations["conv-beh"]; stillPaused {
		t.Fatalf("conv-beh should be removed from PausedConversations after resume")
	}
	if ov, ok := res.State.ConversationOverrides["conv-beh"]; !ok || ov.ExtraInvocations != 2 {
		t.Fatalf("expected ExtraInvocations=2 override, got %+v", res.State.ConversationOverrides)
	}

	r5 := coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-beh", InvocationNum: 5},
	})
	if r5.Decision != ipc.DecisionAllow {
		t.Fatalf("conv-beh after resume = %+v, want allow", r5)
	}
}

func TestCoordinatorTranscriptFatalAndTokenBudget(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 17, 0, 0, 0, time.UTC)

	t.Run("fatal_quota_trips_zero_tolerance_immediately", func(t *testing.T) {
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "data")
		geminiRoot := filepath.Join(tmp, "gemini")
		tp := filepath.Join(geminiRoot, "antigravity", "brain", "conv-q", ".system_generated", "logs", "transcript.jsonl")

		clk := newFakeClock(t0)
		coord, err := NewCoordinator(newTestConfig(geminiRoot), dataDir, CoordinatorDeps{
			WFP:      &mockWFP{},
			ProcNet:  &mockProcNet{},
			Probe:    &mockProbeRunner{reachable: true},
			Notifier: &mockNotifier{},
			NowFn:    clk.Now,
			BootTime: t0,
		})
		if err != nil {
			t.Fatalf("NewCoordinator failed: %v", err)
		}

		coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-q", TranscriptPath: tp},
		})
		appendTranscriptLine(t, tp, map[string]any{
			"step_index": 5,
			"source":     "SYSTEM",
			"type":       "ERROR_MESSAGE",
			"created_at": t0.Add(2 * time.Second).Format(time.RFC3339),
			"error":      "RESOURCE_EXHAUSTED (code 429): quota exceeded",
		})
		coord.Tick(clk.Advance(2 * time.Second))

		snap := coord.StateSnapshot()
		if snap.GlobalState != state.StateTripped || snap.TripCategory != CategoryFatalQuota {
			t.Fatalf("expected immediate TRIPPED (%s), got %+v", CategoryFatalQuota, snap)
		}
	})

	t.Run("success_turn_accumulates_tokens_and_heals_degraded", func(t *testing.T) {
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "data")
		geminiRoot := filepath.Join(tmp, "gemini")
		tp := filepath.Join(geminiRoot, "antigravity", "brain", "conv-tok", ".system_generated", "logs", "transcript.jsonl")

		cfg := newTestConfig(geminiRoot)
		cfg.BehaviorGuard.BudgetMaxTotalTokens = 1000
		cfg.BehaviorGuard.BudgetMaxUncachedTokens = 500
		clk := newFakeClock(t0)

		coord, err := NewCoordinator(cfg, dataDir, CoordinatorDeps{
			WFP:      &mockWFP{},
			ProcNet:  &mockProcNet{},
			Probe:    &mockProbeRunner{reachable: true},
			Notifier: &mockNotifier{},
			NowFn:    clk.Now,
			BootTime: t0,
		})
		if err != nil {
			t.Fatalf("NewCoordinator failed: %v", err)
		}

		coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-tok", TranscriptPath: tp},
		})
		// Fault at +1s -> DEGRADED.
		appendTranscriptLine(t, tp, map[string]any{
			"step_index": 1, "source": "SYSTEM", "type": "ERROR_MESSAGE",
			"created_at": t0.Add(1 * time.Second).Format(time.RFC3339),
			"error":      "UNAVAILABLE (code 503)",
		})
		coord.Tick(clk.Advance(1 * time.Second))
		if coord.StateSnapshot().GlobalState != state.StateDegraded {
			t.Fatal("expected DEGRADED")
		}

		// Success turn at +125s -> heals DEGRADED -> NORMAL AND adds tokens >= 1000 -> pauses conv-tok.
		appendTranscriptLine(t, tp, map[string]any{
			"step_index":        2,
			"source":            "MODEL",
			"type":              "PLANNER_RESPONSE",
			"status":            "DONE",
			"created_at":        t0.Add(125 * time.Second).Format(time.RFC3339),
			"input_tokens":      400,
			"output_tokens":     50,
			"cache_read_tokens": 600,
		})
		coord.Tick(clk.Advance(124 * time.Second))

		snap := coord.StateSnapshot()
		if snap.GlobalState != state.StateNormal {
			t.Fatalf("expected auto-heal to NORMAL after 120s + success turn, got %s", snap.GlobalState)
		}
		if _, paused := snap.PausedConversations["conv-tok"]; !paused {
			t.Fatalf("expected conv-tok paused for token budget, got %+v", snap.PausedConversations)
		}
	})
}

func TestCoordinatorConcurrentProbeDoesNotBlockHooks(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 18, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	clk := newFakeClock(t0)

	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	slowProbe := ProbeFunc(func(ctx context.Context) (bool, string) {
		close(probeStarted)
		<-releaseProbe
		return true, ""
	})

	coord, err := NewCoordinator(newTestConfig(filepath.Join(tmp, "gemini")), dataDir, CoordinatorDeps{
		WFP:      &mockWFP{},
		ProcNet:  &mockProcNet{},
		Probe:    slowProbe,
		Notifier: &mockNotifier{},
		NowFn:    clk.Now,
		BootTime: t0,
	})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	tickDone := make(chan struct{})
	go func() {
		coord.Tick(t0.Add(1 * time.Second))
		close(tickDone)
	}()

	<-probeStarted

	// While ProbeRunner is blocked outside c.mu, HandleHookEvent and StateSnapshot must complete immediately without deadlock.
	hookDone := make(chan ipc.Reply, 1)
	go func() {
		hookDone <- coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-concurrent"},
		})
	}()

	select {
	case rep := <-hookDone:
		if !rep.OK || rep.Decision != ipc.DecisionAllow {
			t.Fatalf("concurrent hook reply = %+v, want allow", rep)
		}
	case <-time.After(1 * time.Second):
		close(releaseProbe)
		t.Fatal("HandleHookEvent blocked on c.mu while ProbeRunner was running")
	}

	_ = coord.StateSnapshot()
	close(releaseProbe)
	<-tickDone
}

func TestCoordinatorSilentStallIsolatedPerConversation(t *testing.T) {
	t0 := time.Date(2026, 11, 24, 19, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	geminiRoot := filepath.Join(tmp, "gemini")
	tpB := filepath.Join(geminiRoot, "antigravity", "brain", "conv-B", ".system_generated", "logs", "transcript.jsonl")

	clk := newFakeClock(t0)
	procMock := &mockProcNet{
		procs: []procnet.ServerProcess{{PID: 444, ExePath: `C:\Antigravity\language_server.exe`, ParentPID: 1}},
	}
	procMock.SetTCP(444, []procnet.TCPEntry{
		{LocalPort: 61001, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 444},
		{LocalPort: 61002, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 444},
		{LocalPort: 61003, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 444},
		{LocalPort: 61004, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 444},
	})

	coord, err := NewCoordinator(newTestConfig(geminiRoot), dataDir, CoordinatorDeps{
		WFP:      &mockWFP{},
		ProcNet:  procMock,
		Probe:    &mockProbeRunner{reachable: true},
		Notifier: &mockNotifier{},
		NowFn:    clk.Now,
		BootTime: t0,
	})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	// Start conv-A (will stall) and conv-B (stays active).
	coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-A"},
	})
	coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-B", TranscriptPath: tpB},
	})

	// Keep conv-B active at +40s and +80s via PreToolUse.
	clk.Advance(40 * time.Second)
	coord.HandleHookEvent(ipc.Message{
		Op: ipc.OpHookEvent,
		Hook: &ipc.HookPayload{
			HookEventName:  "PreToolUse",
			ConversationID: "conv-B",
			ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "a.go"}},
		},
	})
	clk.Advance(40 * time.Second) // +80s
	coord.HandleHookEvent(ipc.Message{
		Op: ipc.OpHookEvent,
		Hook: &ipc.HookPayload{
			HookEventName:  "PreToolUse",
			ConversationID: "conv-B",
			ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "b.go"}},
		},
	})

	// At +92s: conv-A has been silent 92s (> 90s) with 4 :443 sockets -> emits ChannelProcNet once -> DEGRADED.
	coord.Tick(clk.Advance(12 * time.Second))
	snap1 := coord.StateSnapshot()
	if snap1.GlobalState != state.StateDegraded || len(snap1.RecentFaults) != 1 || snap1.RecentFaults[0].Source != string(ChannelProcNet) {
		t.Fatalf("at +92s expected 1 ChannelProcNet fault in DEGRADED, got state=%s faults=%+v", snap1.GlobalState, snap1.RecentFaults)
	}

	// Unrelated conv-B sends PreToolUse and writes transcript.jsonl across +96s..+115s (past the 10s coalesce window).
	// Neither event may reset conv-A's stallFaultEmitted flag or cause conv-A to emit a second fault.
	clk.Advance(4 * time.Second) // +96s
	coord.HandleHookEvent(ipc.Message{
		Op: ipc.OpHookEvent,
		Hook: &ipc.HookPayload{
			HookEventName:  "PreToolUse",
			ConversationID: "conv-B",
			ToolCall:       &ipc.ToolCall{Name: "edit_file", Args: map[string]any{"path": "b.go"}},
		},
	})

	clk.Advance(8 * time.Second) // +104s
	appendTranscriptLine(t, tpB, map[string]any{
		"step_index": 1,
		"source":     "MODEL",
		"type":       "PLANNER_RESPONSE",
		"status":     "DONE",
		"created_at": clk.Now().Format(time.RFC3339),
	})
	coord.Tick(clk.Now())

	clk.Advance(11 * time.Second) // +115s (> 10s after +92s fault)
	coord.HandleHookEvent(ipc.Message{
		Op: ipc.OpHookEvent,
		Hook: &ipc.HookPayload{
			HookEventName:  "PreToolUse",
			ConversationID: "conv-B",
			ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "c.go"}},
		},
	})
	coord.Tick(clk.Now())

	snap2 := coord.StateSnapshot()
	if snap2.GlobalState != state.StateDegraded || len(snap2.RecentFaults) != 1 {
		t.Fatalf("conv-B activity must NOT re-trigger conv-A stall fault, got state=%s faults=%+v", snap2.GlobalState, snap2.RecentFaults)
	}

	// When conv-A itself reports activity (+116s) and then stalls again >90s (+207s), a new stall episode may fire.
	clk.Advance(1 * time.Second) // +116s
	coord.HandleHookEvent(ipc.Message{
		Op: ipc.OpHookEvent,
		Hook: &ipc.HookPayload{
			HookEventName:  "PreToolUse",
			ConversationID: "conv-A",
			ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "d.go"}},
		},
	})
	// Keep conv-B active past +207s while conv-A stalls a second time (and refresh :443 churn in 30s window).
	clk.Advance(65 * time.Second) // +181s
	coord.HandleHookEvent(ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &ipc.HookPayload{HookEventName: "PostInvocation", ConversationID: "conv-B"},
	})
	procMock.SetTCP(444, []procnet.TCPEntry{
		{LocalPort: 62001, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 444},
		{LocalPort: 62002, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 444},
		{LocalPort: 62003, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 444},
		{LocalPort: 62004, RemoteAddr: 0x01010101, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 444},
	})
	coord.Tick(clk.Advance(26 * time.Second)) // +207s: 91s since conv-A's +116s activity; 115s since first fault (<120s short window)

	snap3 := coord.StateSnapshot()
	if snap3.GlobalState != state.StateTripped || len(snap3.RecentFaults) != 2 {
		t.Fatalf("new stall episode on conv-A after own activity should trip, got state=%s faults=%+v", snap3.GlobalState, snap3.RecentFaults)
	}
}

func TestCoordinatorProbeGenFenceAndIdleWakeupGrace(t *testing.T) {
	t.Run("stale_fallback_probe_discarded_after_HandleProbeReport", func(t *testing.T) {
		t0 := time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)
		tmp := t.TempDir()
		clk := newFakeClock(t0)

		probeStarted := make(chan struct{})
		releaseProbe := make(chan struct{})
		slowFailProbe := ProbeFunc(func(ctx context.Context) (bool, string) {
			close(probeStarted)
			<-releaseProbe
			return false, "stale session0 timeout"
		})

		coord, err := NewCoordinator(newTestConfig(filepath.Join(tmp, "gemini")), filepath.Join(tmp, "data"), CoordinatorDeps{
			WFP:      &mockWFP{},
			ProcNet:  &mockProcNet{},
			Probe:    slowFailProbe,
			Notifier: &mockNotifier{},
			NowFn:    clk.Now,
			BootTime: t0,
		})
		if err != nil {
			t.Fatalf("NewCoordinator failed: %v", err)
		}

		// Start an IN_FLIGHT conversation so any recorded probe failure would trigger PROBE_EDGE_FAIL.
		coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-fence"},
		})

		tickDone := make(chan struct{})
		go func() {
			coord.Tick(t0.Add(1 * time.Second))
			close(tickDone)
		}()
		<-probeStarted

		// Newer Tray report arrives while Session 0 fallback probe is still in-flight.
		clk.Set(t0.Add(2 * time.Second))
		coord.HandleProbeReport(ipc.ProbeReport{Reachable: true, Source: "tray"})

		// Now release the stale Session 0 failure -> probeGen++ must discard it completely.
		close(releaseProbe)
		<-tickDone

		out := coord.LastProbeOutcome()
		if !out.Reachable || out.ConsecutiveFails != 0 {
			t.Fatalf("stale fallback probe overwrote newer Tray report: %+v", out)
		}
		if snap := coord.StateSnapshot(); snap.GlobalState != state.StateNormal || len(snap.RecentFaults) != 0 {
			t.Fatalf("stale fallback probe triggered breaker transition: state=%s faults=%+v", snap.GlobalState, snap.RecentFaults)
		}
	})

	t.Run("idle_tray_stays_non_stale_and_waits_for_wakeup_grace", func(t *testing.T) {
		t0 := time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)

		// Case 1: Tray is idle >20s, PreInvocation starts, Session 0 waits during grace, and woken Tray reports.
		tmp1 := t.TempDir()
		clk1 := newFakeClock(t0)
		probeMock1 := &mockProbeRunner{reachable: true}
		coord1, err := NewCoordinator(newTestConfig(filepath.Join(tmp1, "gemini")), filepath.Join(tmp1, "data"), CoordinatorDeps{
			WFP:      &mockWFP{},
			ProcNet:  &mockProcNet{},
			Probe:    probeMock1,
			Notifier: &mockNotifier{},
			NowFn:    clk1.Now,
			BootTime: t0,
		})
		if err != nil {
			t.Fatalf("NewCoordinator case 1 failed: %v", err)
		}

		// Tray reports reachable while idle at t0.
		coord1.HandleProbeReport(ipc.ProbeReport{Reachable: true, Source: "tray"})

		// Idle for 25s (>16s active stale threshold, <68s idle threshold) -> Session 0 must stay quiet.
		coord1.Tick(clk1.Advance(25 * time.Second))
		if probeMock1.Calls() != 0 {
			t.Fatalf("expected 0 fallback calls during 25s idle sleep, got %d", probeMock1.Calls())
		}

		// PreInvocation starts at +25s -> enters wakeup grace window.
		coord1.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-wake"},
		})
		coord1.Tick(clk1.Advance(4 * time.Second)) // +29s (+4s after PreInvocation)
		coord1.Tick(clk1.Advance(4 * time.Second)) // +33s (+8s after PreInvocation)
		if probeMock1.Calls() != 0 {
			t.Fatalf("Session 0 hijacked probe during wakeup grace, calls=%d", probeMock1.Calls())
		}

		// Woken Tray reports reachable at +34s -> Session 0 stays at 0 calls.
		clk1.Advance(1 * time.Second)
		coord1.HandleProbeReport(ipc.ProbeReport{Reachable: true, Source: "tray"})
		coord1.Tick(clk1.Advance(8 * time.Second))
		if probeMock1.Calls() != 0 {
			t.Fatalf("expected 0 fallback calls after woken Tray reported, got %d", probeMock1.Calls())
		}

		// Case 2: Tray actually died while idle -> Session 0 waits through grace, then takes over smoothly.
		tmp2 := t.TempDir()
		clk2 := newFakeClock(t0)
		probeMock2 := &mockProbeRunner{reachable: false, errText: "fallback dead"}
		coord2, err := NewCoordinator(newTestConfig(filepath.Join(tmp2, "gemini")), filepath.Join(tmp2, "data"), CoordinatorDeps{
			WFP:      &mockWFP{},
			ProcNet:  &mockProcNet{},
			Probe:    probeMock2,
			Notifier: &mockNotifier{},
			NowFn:    clk2.Now,
			BootTime: t0,
		})
		if err != nil {
			t.Fatalf("NewCoordinator case 2 failed: %v", err)
		}

		coord2.HandleProbeReport(ipc.ProbeReport{Reachable: true, Source: "tray"})
		clk2.Advance(25 * time.Second)
		coord2.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-dead-tray"},
		})

		coord2.Tick(clk2.Advance(6 * time.Second)) // +6s into grace
		coord2.Tick(clk2.Advance(4 * time.Second)) // +10s into grace
		if probeMock2.Calls() != 0 {
			t.Fatalf("expected 0 fallback calls within wakeup grace, got %d", probeMock2.Calls())
		}

		// Advance past 12s wakeup grace (+13s after PreInvocation, 38s since last Tray report > 16s) -> takeover!
		coord2.Tick(clk2.Advance(3 * time.Second))
		if probeMock2.Calls() != 1 {
			t.Fatalf("expected Session 0 takeover after wakeup grace expired, got calls=%d", probeMock2.Calls())
		}
		if snap := coord2.StateSnapshot(); snap.GlobalState != state.StateDegraded {
			t.Fatalf("expected DEGRADED on Session 0 takeover fail, got %s", snap.GlobalState)
		}
	})
}

func TestCoordinatorColdStartTrippedManualTripUpdatesIncidentActions(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 17, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	incDir := filepath.Join(dataDir, "incidents")

	const tripID = "trip-cold-manual-1"
	if err := state.SaveAtomic(filepath.Join(dataDir, "state.json"), state.State{
		SchemaVersion: state.CurrentSchemaVersion,
		GlobalState:   state.StateTripped,
		WFPGateActive: false,
		TripID:        tripID,
		TripCategory:  CategoryNetworkConsecutive,
		TripReason:    "3 consecutive faults",
		TrippedAt:     "2026-11-28T16:50:00Z",
		UpdatedAt:     "2026-11-28T16:50:00Z",
	}); err != nil {
		t.Fatalf("SaveAtomic state: %v", err)
	}
	incPath, err := state.WriteIncident(incDir, state.Incident{
		TripID:        tripID,
		StartedAt:     "2026-11-28T16:45:00Z",
		TrippedAt:     "2026-11-28T16:50:00Z",
		DurationSec:   300,
		Category:      CategoryNetworkConsecutive,
		TriggerReason: "3 consecutive faults",
		ActionsTaken: state.IncidentActions{
			Stage1HookLatched:    true,
			Stage2WFPEnabled:     false,
			DisconnectedTCPCount: 0,
		},
	})
	if err != nil {
		t.Fatalf("WriteIncident: %v", err)
	}

	clk := newFakeClock(t0)
	wfpMock := &mockWFP{killedCount: 4}
	procMock := &mockProcNet{
		procs: []procnet.ServerProcess{{PID: 7070, ExePath: `C:\Antigravity\language_server.exe`, ParentPID: 1}},
	}
	coord, err := NewCoordinator(newTestConfig(filepath.Join(tmp, "gemini")), dataDir, CoordinatorDeps{
		WFP:      wfpMock,
		ProcNet:  procMock,
		Probe:    &mockProbeRunner{reachable: true},
		Notifier: &mockNotifier{},
		NowFn:    clk.Now,
		BootTime: t0,
	})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}
	if wfpMock.Active() {
		t.Fatal("cold-start must NOT auto-engage WFP")
	}

	reply := coord.HandleControl(ipc.Message{Op: ipc.OpTrip, Reason: "manual stop after restart"})
	if !reply.OK || reply.State == nil || !reply.State.WFPGateActive {
		t.Fatalf("OpTrip after cold-start TRIPPED = %+v, want WFPGateActive=true", reply)
	}

	gotPath, updatedInc := findOnlyIncident(t, dataDir)
	if gotPath != incPath {
		t.Fatalf("incident path changed: got %q, want %q", gotPath, incPath)
	}
	if !updatedInc.ActionsTaken.Stage1HookLatched || !updatedInc.ActionsTaken.Stage2WFPEnabled || updatedInc.ActionsTaken.DisconnectedTCPCount != 4 {
		t.Fatalf("incident actions_taken not updated after manual OpTrip: %+v", updatedInc.ActionsTaken)
	}
}

func TestCoordinatorOpStatusAlertCursorProgression(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 18, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	clk := newFakeClock(t0)
	coord, err := NewCoordinator(newTestConfig(filepath.Join(tmp, "gemini")), dataDir, CoordinatorDeps{
		WFP:      &mockWFP{},
		ProcNet:  &mockProcNet{},
		Probe:    &mockProbeRunner{reachable: true},
		Notifier: &mockNotifier{},
		NowFn:    clk.Now,
		BootTime: t0,
	})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	st0 := coord.HandleControl(ipc.Message{Op: ipc.OpStatus})
	if !st0.OK || st0.LatestAlertID != 0 || len(st0.Alerts) != 0 {
		t.Fatalf("initial OpStatus = %+v, want empty alerts", st0)
	}

	coord.HandleHookEvent(ipc.Message{
		Op: ipc.OpHookEvent,
		Hook: &ipc.HookPayload{
			HookEventName:  "PreInvocation",
			ConversationID: "conv-alerts-12345678",
			WorkspacePaths: []string{`D:\Work\MyProj`},
			LastUserInput:  "帮我检查构建状态",
		},
	})
	for i := 1; i <= 20; i++ {
		clk.Advance(2 * time.Second)
		coord.HandleHookEvent(ipc.Message{
			Op: ipc.OpHookEvent,
			Hook: &ipc.HookPayload{
				HookEventName:  "PreToolUse",
				ConversationID: "conv-alerts-12345678",
				ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "x.go"}},
			},
		})
	}

	st1 := coord.HandleControl(ipc.Message{Op: ipc.OpStatus, SinceAlertID: 0})
	if len(st1.Alerts) != 2 || st1.LatestAlertID != 2 {
		t.Fatalf("expected 2 alerts (10x + 20x FORCE_ASK), got alerts=%+v latest=%d", st1.Alerts, st1.LatestAlertID)
	}
	if st1.Alerts[0].Title != "Watchdog 重复工具调用确认" ||
		st1.Alerts[0].ConversationID != "conv-alerts-12345678" ||
		st1.Alerts[0].ToolName != "read_file" ||
		!strings.Contains(st1.Alerts[0].Body, "MyProj") ||
		!strings.Contains(st1.Alerts[0].Body, "帮我检查构建状态") {
		t.Fatalf("expected alert #1 with conv metadata, got %+v", st1.Alerts[0])
	}

	logRaw, err := os.ReadFile(filepath.Join(dataDir, "logs", "watchdog.log"))
	if err != nil || !strings.Contains(string(logRaw), "REPEAT_TOOL") || !strings.Contains(string(logRaw), "conv-alerts-12345678") {
		t.Fatalf("expected REPEAT_TOOL entry in watchdog.log, err=%v log=%q", err, string(logRaw))
	}

	coord.HandleControl(ipc.Message{Op: ipc.OpTrip, Reason: "manual stop"})
	st2 := coord.HandleControl(ipc.Message{Op: ipc.OpStatus, SinceAlertID: st1.LatestAlertID})
	if len(st2.Alerts) != 1 || st2.Alerts[0].ID != 3 || st2.LatestAlertID != 3 {
		t.Fatalf("expected only alert #3 after cursor=2, got alerts=%+v latest=%d", st2.Alerts, st2.LatestAlertID)
	}
}

func TestCoordinatorAlertPreferencesAndConversationLabels(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 22, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	geminiRoot := filepath.Join(tmp, "gemini")
	clk := newFakeClock(t0)
	notifier := &mockNotifier{}

	cfg := newTestConfig(geminiRoot)
	cfg.BehaviorGuard.BudgetMaxInvocations = 2
	coord, err := NewCoordinator(cfg, dataDir, CoordinatorDeps{
		WFP:      &mockWFP{},
		ProcNet:  &mockProcNet{},
		Probe:    &mockProbeRunner{reachable: true},
		Notifier: notifier,
		NowFn:    clk.Now,
		BootTime: t0,
	})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}

	convID := "b1158496-d58a-4e03-99f0-6bcc3dd42c48"
	coord.HandleHookEvent(ipc.Message{
		Op: ipc.OpHookEvent,
		Hook: &ipc.HookPayload{
			HookEventName:  "PreInvocation",
			ConversationID: convID,
			WorkspacePaths: []string{`D:\Dev\AI-Toolbox`},
			LastUserInput:  "监控测试运行并清理临时文件",
		},
	})

	snap := coord.StateSnapshot()
	inf, ok := snap.InFlightConversations[convID]
	if !ok || !strings.Contains(inf.Label, "AI-Toolbox") || !strings.Contains(inf.Label, "#b1158496") {
		t.Fatalf("expected labeled InFlightConversation, got %+v", snap.InFlightConversations)
	}

	for i := 1; i <= 10; i++ {
		clk.Advance(2 * time.Second)
		r := coord.HandleHookEvent(ipc.Message{
			Op: ipc.OpHookEvent,
			Hook: &ipc.HookPayload{
				HookEventName:  "PreToolUse",
				ConversationID: convID,
				ToolCall:       &ipc.ToolCall{Name: "manage_task", Args: map[string]any{"Action": "list"}},
			},
		})
		if i == 10 && (r.Decision != ipc.DecisionForceAsk || !strings.Contains(r.Reason, "AI-Toolbox")) {
			t.Fatalf("call #10 = %+v, want force_ask with label", r)
		}
	}

	snapAfterAsk := coord.StateSnapshot()
	if snapAfterAsk.LastToolAlert == nil || snapAfterAsk.LastToolAlert.ToolName != "manage_task" || snapAfterAsk.LastToolAlert.Count != 10 {
		t.Fatalf("expected LastToolAlert recorded, got %+v", snapAfterAsk.LastToolAlert)
	}

	// Ignore tool -> 20th call must not trigger force_ask or toast.
	rep := coord.HandleControl(ipc.Message{
		Op: ipc.OpUpdateAlertPrefs,
		AlertPref: &ipc.AlertPrefUpdate{
			Action:   "ignore_tool",
			ToolName: "manage_task",
		},
	})
	if !rep.OK || len(rep.State.AlertPreferences.IgnoredTools) != 1 {
		t.Fatalf("ignore_tool failed: %+v", rep)
	}
	beforeCalls := len(notifier.Toasts())
	for i := 11; i <= 20; i++ {
		clk.Advance(2 * time.Second)
		r := coord.HandleHookEvent(ipc.Message{
			Op: ipc.OpHookEvent,
			Hook: &ipc.HookPayload{
				HookEventName:  "PreToolUse",
				ConversationID: convID,
				ToolCall:       &ipc.ToolCall{Name: "manage_task", Args: map[string]any{"Action": "list"}},
			},
		})
		if r.Decision != ipc.DecisionAllow {
			t.Fatalf("ignored tool call #%d = %+v, want allow", i, r)
		}
	}
	if len(notifier.Toasts()) != beforeCalls {
		t.Fatalf("ignored tool emitted unexpected toast")
	}

	// Unignore tool & ignore conversation -> still suppressed; persistence across restart verified.
	coord.HandleControl(ipc.Message{
		Op:        ipc.OpUpdateAlertPrefs,
		AlertPref: &ipc.AlertPrefUpdate{Action: "unignore_tool", ToolName: "manage_task"},
	})
	repConv := coord.HandleControl(ipc.Message{
		Op:        ipc.OpUpdateAlertPrefs,
		AlertPref: &ipc.AlertPrefUpdate{Action: "ignore_conv", ConversationID: convID},
	})
	if !repConv.OK || repConv.State.AlertPreferences.IgnoredConversations[convID] == "" {
		t.Fatalf("ignore_conv failed: %+v", repConv)
	}

	// Restart coordinator and verify persisted ignore rules remain active.
	coord2, err := NewCoordinator(cfg, dataDir, CoordinatorDeps{
		WFP:      &mockWFP{},
		ProcNet:  &mockProcNet{},
		Probe:    &mockProbeRunner{reachable: true},
		Notifier: notifier,
		NowFn:    clk.Now,
		BootTime: clk.Now(),
	})
	if err != nil {
		t.Fatalf("NewCoordinator restart failed: %v", err)
	}
	for i := 1; i <= 12; i++ {
		clk.Advance(2 * time.Second)
		r := coord2.HandleHookEvent(ipc.Message{
			Op: ipc.OpHookEvent,
			Hook: &ipc.HookPayload{
				HookEventName:  "PreToolUse",
				ConversationID: convID,
				ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "z.go"}},
			},
		})
		if r.Decision != ipc.DecisionAllow {
			t.Fatalf("persisted ignored conv call #%d = %+v, want allow", i, r)
		}
	}

	// Toggle mute: repeat_tool suppressed, global OpTrip toast MUST still fire.
	coord2.HandleControl(ipc.Message{Op: ipc.OpUpdateAlertPrefs, AlertPref: &ipc.AlertPrefUpdate{Action: "unignore_conv", ConversationID: convID}})
	coord2.HandleControl(ipc.Message{Op: ipc.OpUpdateAlertPrefs, AlertPref: &ipc.AlertPrefUpdate{Action: "toggle_mute"}})
	beforeMuteToasts := len(notifier.Toasts())
	for i := 1; i <= 10; i++ {
		clk.Advance(2 * time.Second)
		r := coord2.HandleHookEvent(ipc.Message{
			Op: ipc.OpHookEvent,
			Hook: &ipc.HookPayload{
				HookEventName:  "PreToolUse",
				ConversationID: convID,
				ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "m.go"}},
			},
		})
		if r.Decision != ipc.DecisionAllow {
			t.Fatalf("muted repeat tool call #%d = %+v, want allow", i, r)
		}
	}
	if len(notifier.Toasts()) != beforeMuteToasts {
		t.Fatalf("muted behavior alerts emitted toast unexpectedly")
	}

	coord2.HandleControl(ipc.Message{Op: ipc.OpTrip, Reason: "critical check"})
	if len(notifier.Toasts()) != beforeMuteToasts+1 {
		t.Fatalf("expected global OpTrip toast even when behavior alerts are muted")
	}

	repClear := coord2.HandleControl(ipc.Message{Op: ipc.OpUpdateAlertPrefs, AlertPref: &ipc.AlertPrefUpdate{Action: "clear_all"}})
	if !repClear.OK || repClear.State.AlertPreferences.MuteBehaviorAlerts ||
		len(repClear.State.AlertPreferences.IgnoredTools) != 0 ||
		len(repClear.State.AlertPreferences.IgnoredConversations) != 0 {
		t.Fatalf("clear_all did not reset prefs: %+v", repClear)
	}
}

func TestCoordinatorBehaviorGuardToggleAndFloodSuppression(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	geminiRoot := filepath.Join(tmp, "gemini")
	clk := newFakeClock(t0)

	// Verify config.Default leaves BehaviorGuard OFF out of the box.
	defaultCfg := config.Default("", "")
	defaultCfg.GeminiRoot = geminiRoot
	defaultCfg.BehaviorGuard.BudgetMaxInvocations = 2
	coord, err := NewCoordinator(defaultCfg, dataDir, CoordinatorDeps{
		WFP:      &mockWFP{},
		ProcNet:  &mockProcNet{},
		Probe:    &mockProbeRunner{reachable: true},
		Notifier: &mockNotifier{},
		NowFn:    clk.Now,
		BootTime: t0,
	})
	if err != nil {
		t.Fatalf("NewCoordinator failed: %v", err)
	}
	if snap := coord.StateSnapshot(); snap.BehaviorGuardActive {
		t.Fatalf("expected BehaviorGuardActive=false with default config")
	}

	// Exceeding invocations & repeat calls with default config does NOT pause when BehaviorGuard is OFF.
	for i := 1; i <= 15; i++ {
		clk.Advance(time.Second)
		r := coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-heavy", InvocationNum: i},
		})
		if r.Decision != ipc.DecisionAllow {
			t.Fatalf("default config PreInvocation #%d = %+v, want allow", i, r)
		}
		tr := coord.HandleHookEvent(ipc.Message{
			Op: ipc.OpHookEvent,
			Hook: &ipc.HookPayload{
				HookEventName:  "PreToolUse",
				ConversationID: "conv-heavy",
				ToolCall:       &ipc.ToolCall{Name: "read_file", Args: map[string]any{"path": "a.go"}},
			},
		})
		if tr.Decision != ipc.DecisionAllow {
			t.Fatalf("default config PreToolUse #%d = %+v, want allow", i, tr)
		}
		coord.HandleHookEvent(ipc.Message{
			Op:   ipc.OpHookEvent,
			Hook: &ipc.HookPayload{HookEventName: "Stop", ConversationID: "conv-heavy"},
		})
	}

	// Enable BehaviorGuard at runtime -> hitting BudgetMaxInvocations pauses conv-budget and sets SuppressInject properly.
	repOn := coord.HandleControl(ipc.Message{
		Op:        ipc.OpUpdateAlertPrefs,
		AlertPref: &ipc.AlertPrefUpdate{Action: "set_behavior_guard", Enabled: true},
	})
	if !repOn.OK || !repOn.State.BehaviorGuardActive {
		t.Fatalf("set_behavior_guard(true) failed: %+v", repOn)
	}
	// Invocation 1 allowed, 2nd hits budget=2 -> 1st terminate has SuppressInject=false, 2nd..20th have SuppressInject=true!
	if r1 := coord.HandleHookEvent(ipc.Message{Op: ipc.OpHookEvent, Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-budget"}}); r1.Decision != ipc.DecisionAllow {
		t.Fatalf("conv-budget inv 1 = %+v, want allow", r1)
	}
	coord.HandleHookEvent(ipc.Message{Op: ipc.OpHookEvent, Hook: &ipc.HookPayload{HookEventName: "Stop", ConversationID: "conv-budget"}})

	rFirstStop := coord.HandleHookEvent(ipc.Message{Op: ipc.OpHookEvent, Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-budget"}})
	if rFirstStop.Decision != ipc.DecisionTerminate || rFirstStop.SuppressInject {
		t.Fatalf("1st pause terminate = %+v, want DecisionTerminate with SuppressInject=false", rFirstStop)
	}
	for i := 2; i <= 10; i++ {
		rDup := coord.HandleHookEvent(ipc.Message{Op: ipc.OpHookEvent, Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-budget"}})
		if rDup.Decision != ipc.DecisionTerminate || !rDup.SuppressInject {
			t.Fatalf("repeat pause terminate #%d = %+v, want DecisionTerminate with SuppressInject=true", i, rDup)
		}
	}

	// Toggle BehaviorGuard OFF -> clears paused conversations immediately, persists across restart, and still allows global OpTrip.
	repOff := coord.HandleControl(ipc.Message{
		Op:        ipc.OpUpdateAlertPrefs,
		AlertPref: &ipc.AlertPrefUpdate{Action: "toggle_behavior_guard"},
	})
	if !repOff.OK || repOff.State.BehaviorGuardActive || len(repOff.State.PausedConversations) != 0 {
		t.Fatalf("toggle_behavior_guard OFF failed: %+v", repOff)
	}
	coord2, err := NewCoordinator(defaultCfg, dataDir, CoordinatorDeps{
		WFP:      &mockWFP{},
		ProcNet:  &mockProcNet{},
		Probe:    &mockProbeRunner{reachable: true},
		Notifier: &mockNotifier{},
		NowFn:    clk.Now,
		BootTime: clk.Now(),
	})
	if err != nil {
		t.Fatalf("restart NewCoordinator failed: %v", err)
	}
	if snap := coord2.StateSnapshot(); snap.BehaviorGuardActive {
		t.Fatalf("expected persisted BehaviorGuardActive=false across restart")
	}

	// Global OpTrip still trips and suppresses repeat inject after 1st notice!
	if tripRep := coord2.HandleControl(ipc.Message{Op: ipc.OpTrip, Reason: "manual stop"}); !tripRep.OK {
		t.Fatalf("OpTrip failed: %+v", tripRep)
	}
	t1 := coord2.HandleHookEvent(ipc.Message{Op: ipc.OpHookEvent, Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-trip-flood"}})
	if t1.Decision != ipc.DecisionTerminate || t1.SuppressInject {
		t.Fatalf("1st trip terminate = %+v, want SuppressInject=false", t1)
	}
	t2 := coord2.HandleHookEvent(ipc.Message{Op: ipc.OpHookEvent, Hook: &ipc.HookPayload{HookEventName: "PreInvocation", ConversationID: "conv-trip-flood"}})
	if t2.Decision != ipc.DecisionTerminate || !t2.SuppressInject {
		t.Fatalf("2nd trip terminate = %+v, want SuppressInject=true", t2)
	}
}
