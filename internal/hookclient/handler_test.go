package hookclient

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/murphylaw233/antigravity-watchdog/internal/ipc"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
	"golang.org/x/sys/windows"
)

func testPipeSDDL(t *testing.T) string {
	t.Helper()
	tok := windows.GetCurrentProcessToken()
	tu, err := tok.GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser: %v", err)
	}
	sddl := ipc.BuildPipeSDDL(tu.User.Sid.String())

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

func decodeMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid output JSON %q: %v", string(raw), err)
	}
	return m
}

func assertEmptyJSON(t *testing.T, raw []byte) {
	t.Helper()
	if string(raw) != "{}" {
		t.Fatalf("got %q, want \"{}\"", string(raw))
	}
}

func assertAllowToolJSON(t *testing.T, raw []byte) {
	t.Helper()
	m := decodeMap(t, raw)
	if m["decision"] != "allow" || len(m) != 1 {
		t.Fatalf("got %q, want {\"decision\":\"allow\"}", string(raw))
	}
}

func assertTerminateWithContains(t *testing.T, raw []byte, substrs ...string) {
	t.Helper()
	m := decodeMap(t, raw)
	if m["terminationBehavior"] != "terminate" {
		t.Fatalf("terminationBehavior = %v, want terminate (raw=%s)", m["terminationBehavior"], string(raw))
	}
	steps, ok := m["injectSteps"].([]any)
	if !ok || len(steps) == 0 {
		t.Fatalf("injectSteps missing or empty: %s", string(raw))
	}
	step0, ok := steps[0].(map[string]any)
	if !ok {
		t.Fatalf("injectSteps[0] not object: %s", string(raw))
	}
	errMsg, ok := step0["errorMessage"].(map[string]any)
	if !ok {
		t.Fatalf("errorMessage not object: %s", string(raw))
	}
	userMsg, _ := errMsg["userMessage"].(string)
	for _, sub := range substrs {
		if !strings.Contains(userMsg, sub) {
			t.Fatalf("userMessage %q missing %q", userMsg, sub)
		}
	}
}

func TestHookClientTrippedOfflineAndOnline(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	st := state.Default()
	st.GlobalState = state.StateTripped
	st.TripID = "trip-999"
	st.TripReason = "连续网络请求超时"
	if err := state.SaveAtomic(statePath, st); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}

	offlinePipe := fmt.Sprintf(`\\.\pipe\ag-hook-offline-%d`, os.Getpid())

	// Offline enforcement
	out := Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"c1"}`), statePath, offlinePipe, 300*time.Millisecond)
	assertTerminateWithContains(t, out, "trip-999", "连续网络请求超时")

	out = Process([]byte(`{"hookEventName":"PostInvocation","conversationId":"c1"}`), statePath, offlinePipe, 300*time.Millisecond)
	assertTerminateWithContains(t, out, "trip-999", "连续网络请求超时")

	out = Process([]byte(`{"hookEventName":"PreToolUse","conversationId":"c1","toolCall":{"id":"1","name":"run_command"}}`), statePath, offlinePipe, 300*time.Millisecond)
	m := decodeMap(t, out)
	if m["decision"] != "deny" {
		t.Fatalf("PreToolUse decision = %v, want deny (raw=%s)", m["decision"], string(out))
	}

	out = Process([]byte(`{"hookEventName":"SessionStart","conversationId":"c1"}`), statePath, offlinePipe, 300*time.Millisecond)
	assertEmptyJSON(t, out)

	out = Process([]byte(`{"hookEventName":"Stop","conversationId":"c1"}`), statePath, offlinePipe, 300*time.Millisecond)
	assertEmptyJSON(t, out)

	// Online pipe returning allow must still be overridden by TRIPPED state.json.
	onlinePipe := fmt.Sprintf(`\\.\pipe\ag-hook-tripped-online-%d`, os.Getpid())
	stopSeen := make(chan string, 1)
	ln, err := ipc.ListenOn(onlinePipe, testPipeSDDL(t), func(msg ipc.Message) ipc.Reply {
		if msg.Hook != nil && msg.Hook.HookEventName == "Stop" {
			stopSeen <- msg.Hook.ConversationID
		}
		return ipc.Reply{OK: true, Decision: ipc.DecisionAllow}
	})
	if err != nil {
		t.Fatalf("ListenOn: %v", err)
	}
	defer ln.Close()

	out = Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"c2"}`), statePath, onlinePipe, 300*time.Millisecond)
	assertTerminateWithContains(t, out, "trip-999")

	out = Process([]byte(`{"hookEventName":"PreToolUse","conversationId":"c2"}`), statePath, onlinePipe, 300*time.Millisecond)
	m = decodeMap(t, out)
	if m["decision"] != "deny" {
		t.Fatalf("PreToolUse online when tripped decision = %v, want deny", m["decision"])
	}

	out = Process([]byte(`{"hookEventName":"Stop","conversationId":"c2"}`), statePath, onlinePipe, 300*time.Millisecond)
	assertEmptyJSON(t, out)
	select {
	case gotConv := <-stopSeen:
		if gotConv != "c2" {
			t.Fatalf("Stop forwarded conv = %q, want c2", gotConv)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected Stop to notify online pipe even while TRIPPED")
	}
}

func TestHookClientNormalAndPausedAndCorrupt(t *testing.T) {
	dir := t.TempDir()
	offlinePipe := fmt.Sprintf(`\\.\pipe\ag-hook-normal-offline-%d`, os.Getpid())

	// 1. Corrupt state.json -> fail-open ({} for turn hooks, {"decision":"allow"} for PreToolUse)
	corruptPath := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte(`{"global_state":`), 0o600); err != nil {
		t.Fatalf("WriteFile corrupt: %v", err)
	}
	assertEmptyJSON(t, Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"c1"}`), corruptPath, offlinePipe, 300*time.Millisecond))
	assertAllowToolJSON(t, Process([]byte(`{"hookEventName":"PreToolUse","conversationId":"c1"}`), corruptPath, offlinePipe, 300*time.Millisecond))

	// Missing state.json -> fail-open ({} for turn hooks, {"decision":"allow"} for PreToolUse)
	missingPath := filepath.Join(dir, "missing.json")
	assertEmptyJSON(t, Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"c1"}`), missingPath, offlinePipe, 300*time.Millisecond))
	assertAllowToolJSON(t, Process([]byte(`{"hookEventName":"PreToolUse","conversationId":"c1"}`), missingPath, offlinePipe, 300*time.Millisecond))

	// 2. NORMAL + paused conversation + offline pipe
	statePath := filepath.Join(dir, "state.json")
	st := state.Default()
	st.PausedConversations["conv-paused"] = state.PausedConversation{
		Reason:   "单任务 Token 超出阈值",
		PausedAt: "2026-11-28T10:00:00Z",
	}
	if err := state.SaveAtomic(statePath, st); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}

	// Invalid stdin JSON -> fail-open ({} generically, {"decision":"allow"} when PreToolUse)
	assertEmptyJSON(t, Process([]byte(`{not-json`), statePath, offlinePipe, 300*time.Millisecond))
	assertAllowToolJSON(t, Process([]byte(`{"hookEventName":"PreToolUse",not-json`), statePath, offlinePipe, 300*time.Millisecond))

	// NORMAL + offline pipe for non-paused conversation -> fail-open
	assertEmptyJSON(t, Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"conv-ok"}`), statePath, offlinePipe, 300*time.Millisecond))
	assertAllowToolJSON(t, Process([]byte(`{"hookEventName":"PreToolUse","conversationId":"conv-ok"}`), statePath, offlinePipe, 300*time.Millisecond))

	// Paused conversation -> PreInvocation/PostInvocation terminate, PreToolUse deny
	out := Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"conv-paused"}`), statePath, offlinePipe, 300*time.Millisecond)
	assertTerminateWithContains(t, out, "单任务 Token 超出阈值")
	out = Process([]byte(`{"hookEventName":"PostInvocation","conversationId":"conv-paused"}`), statePath, offlinePipe, 300*time.Millisecond)
	assertTerminateWithContains(t, out, "单任务 Token 超出阈值")
	out = Process([]byte(`{"hookEventName":"PreToolUse","conversationId":"conv-paused"}`), statePath, offlinePipe, 300*time.Millisecond)
	m := decodeMap(t, out)
	if m["decision"] != "deny" {
		t.Fatalf("paused PreToolUse decision = %v, want deny", m["decision"])
	}

	// 3. NORMAL + online pipe
	onlinePipe := fmt.Sprintf(`\\.\pipe\ag-hook-normal-online-%d`, os.Getpid())
	var nextReply ipc.Reply
	ln, err := ipc.ListenOn(onlinePipe, testPipeSDDL(t), func(msg ipc.Message) ipc.Reply {
		return nextReply
	})
	if err != nil {
		t.Fatalf("ListenOn: %v", err)
	}
	defer ln.Close()

	// Pipe says "allow" -> PreToolUse returns {"decision":"allow"} (required by Antigravity PreToolUse schema)
	nextReply = ipc.Reply{OK: true, Decision: ipc.DecisionAllow}
	out = Process([]byte(`{"hookEventName":"PreToolUse","conversationId":"conv-ok"}`), statePath, onlinePipe, 300*time.Millisecond)
	assertAllowToolJSON(t, out)

	// Pipe says !OK -> fail-open
	nextReply = ipc.Reply{OK: false, Decision: ipc.DecisionDeny, Error: "internal failure"}
	out = Process([]byte(`{"hookEventName":"PreToolUse","conversationId":"conv-ok"}`), statePath, onlinePipe, 300*time.Millisecond)
	assertAllowToolJSON(t, out)

	// Pipe says "force_ask" -> PreToolUse returns decision: "force_ask"
	nextReply = ipc.Reply{OK: true, Decision: ipc.DecisionForceAsk, Reason: "[Watchdog] 检测到短时间内多次重复相同工具调用，请确认是否继续。"}
	out = Process([]byte(`{"hookEventName":"PreToolUse","conversationId":"conv-ok"}`), statePath, onlinePipe, 300*time.Millisecond)
	m = decodeMap(t, out)
	if m["decision"] != "force_ask" {
		t.Fatalf("PreToolUse decision = %v, want force_ask", m["decision"])
	}

	// Pipe says "deny" -> PreToolUse returns decision: "deny"
	nextReply = ipc.Reply{OK: true, Decision: ipc.DecisionDeny, Reason: "blocked by policy"}
	out = Process([]byte(`{"hookEventName":"PreToolUse","conversationId":"conv-ok"}`), statePath, onlinePipe, 300*time.Millisecond)
	m = decodeMap(t, out)
	if m["decision"] != "deny" || m["reason"] != "blocked by policy" {
		t.Fatalf("PreToolUse deny mismatch: %s", string(out))
	}

	// Pipe says "terminate" on PreInvocation -> terminate JSON
	nextReply = ipc.Reply{OK: true, Decision: ipc.DecisionTerminate, UserMessage: "动态中止提示"}
	out = Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"conv-ok"}`), statePath, onlinePipe, 300*time.Millisecond)
	assertTerminateWithContains(t, out, "动态中止提示")
}

func TestHookClientLatencyBudget(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	st := state.Default()
	st.GlobalState = state.StateTripped
	st.TripID = "trip-bench"
	st.TripReason = "latency check"
	if err := state.SaveAtomic(statePath, st); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}

	offlinePipe := fmt.Sprintf(`\\.\pipe\ag-hook-latency-%d`, os.Getpid())
	stdin := []byte(`{"hookEventName":"PreInvocation","conversationId":"conv-lat"}`)

	// Warm-up call
	_ = Process(stdin, statePath, offlinePipe, 300*time.Millisecond)

	const iters = 100
	start := time.Now()
	for i := 0; i < iters; i++ {
		out := Process(stdin, statePath, offlinePipe, 300*time.Millisecond)
		if len(out) == 0 {
			t.Fatal("empty output")
		}
	}
	avg := time.Since(start) / iters
	t.Logf("offline TRIPPED Process() average latency over %d calls: %v", iters, avg)
	if avg >= 5*time.Millisecond {
		t.Fatalf("average latency %v >= 5ms budget", avg)
	}
}

func TestHookClientUTF8BOMStdinAndState(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	offlinePipe := fmt.Sprintf(`\\.\pipe\ag-hook-bom-offline-%d`, os.Getpid())

	st := state.Default()
	st.GlobalState = state.StateTripped
	st.TripID = "trip-bom"
	st.TripReason = "bom trip check"
	if err := state.SaveAtomic(statePath, st); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}
	rawState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("ReadFile state: %v", err)
	}
	if err := os.WriteFile(statePath, append([]byte{0xEF, 0xBB, 0xBF}, rawState...), 0o600); err != nil {
		t.Fatalf("WriteFile state with BOM: %v", err)
	}

	bomStdin := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"hookEventName":"PreInvocation","conversationId":"conv-bom"}`)...)
	out := Process(bomStdin, statePath, offlinePipe, 300*time.Millisecond)
	assertTerminateWithContains(t, out, "trip-bom")

	bomToolStdin := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"hookEventName":"PreToolUse","conversationId":"conv-bom"}`)...)
	m := decodeMap(t, Process(bomToolStdin, statePath, offlinePipe, 300*time.Millisecond))
	if m["decision"] != "deny" {
		t.Fatalf("BOM PreToolUse while TRIPPED decision = %v, want deny", m["decision"])
	}
}

func TestHookClientSuppressInjectPreventsChatFlooding(t *testing.T) {
	dir := t.TempDir()

	// 1. Online TRIPPED with SuppressInject=true -> silent terminate (no injectSteps).
	trippedPath := filepath.Join(dir, "tripped.json")
	stTrip := state.Default()
	stTrip.GlobalState = state.StateTripped
	stTrip.TripID = "trip-flood"
	stTrip.TripReason = "network outage"
	if err := state.SaveAtomic(trippedPath, stTrip); err != nil {
		t.Fatalf("SaveAtomic tripped: %v", err)
	}

	var nextReply ipc.Reply
	pipeName := fmt.Sprintf(`\\.\pipe\ag-hook-suppress-%d`, os.Getpid())
	ln, err := ipc.ListenOn(pipeName, testPipeSDDL(t), func(msg ipc.Message) ipc.Reply {
		return nextReply
	})
	if err != nil {
		t.Fatalf("ListenOn: %v", err)
	}
	defer ln.Close()

	nextReply = ipc.Reply{OK: true, Decision: ipc.DecisionTerminate, SuppressInject: true}
	outTripSilent := Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"c-flood"}`), trippedPath, pipeName, 300*time.Millisecond)
	if string(outTripSilent) != `{"terminationBehavior":"terminate"}` {
		t.Fatalf("online TRIPPED SuppressInject=true = %s, want silent terminate", string(outTripSilent))
	}

	// 2. Online PAUSED: SuppressInject=false -> injectSteps + terminate; SuppressInject=true -> silent terminate; DecisionAllow -> {}.
	pausedPath := filepath.Join(dir, "paused.json")
	stPause := state.Default()
	stPause.PausedConversations["c-pause"] = state.PausedConversation{
		Reason:   "invocation budget exceeded",
		PausedAt: "2026-11-29T10:00:00Z",
	}
	if err := state.SaveAtomic(pausedPath, stPause); err != nil {
		t.Fatalf("SaveAtomic paused: %v", err)
	}

	nextReply = ipc.Reply{OK: true, Decision: ipc.DecisionTerminate, SuppressInject: false, Reason: "invocation budget exceeded"}
	outPauseFirst := Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"c-pause"}`), pausedPath, pipeName, 300*time.Millisecond)
	assertTerminateWithContains(t, outPauseFirst, "invocation budget exceeded")

	nextReply = ipc.Reply{OK: true, Decision: ipc.DecisionTerminate, SuppressInject: true}
	outPauseRepeat := Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"c-pause"}`), pausedPath, pipeName, 300*time.Millisecond)
	if string(outPauseRepeat) != `{"terminationBehavior":"terminate"}` {
		t.Fatalf("online PAUSED SuppressInject=true = %s, want silent terminate", string(outPauseRepeat))
	}

	nextReply = ipc.Reply{OK: true, Decision: ipc.DecisionAllow}
	outPauseUnblocked := Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"c-pause"}`), pausedPath, pipeName, 300*time.Millisecond)
	assertEmptyJSON(t, outPauseUnblocked)

	// 3. Offline PAUSED -> still fail-closed with injectSteps + terminate.
	offlinePipe := fmt.Sprintf(`\\.\pipe\ag-hook-suppress-offline-%d`, os.Getpid())
	outOffline := Process([]byte(`{"hookEventName":"PreInvocation","conversationId":"c-pause"}`), pausedPath, offlinePipe, 300*time.Millisecond)
	assertTerminateWithContains(t, outOffline, "invocation budget exceeded")
}
