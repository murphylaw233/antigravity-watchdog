package ipc

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/murphylaw233/antigravity-watchdog/internal/state"
	"golang.org/x/sys/windows"
)

func TestBuildPipeSDDL(t *testing.T) {
	cases := []struct {
		name    string
		userSID string
		want    string
	}{
		{
			name:    "empty",
			userSID: "",
			want:    "D:P(A;;GA;;;SY)(A;;GA;;;BA)",
		},
		{
			name:    "whitespace",
			userSID: "   ",
			want:    "D:P(A;;GA;;;SY)(A;;GA;;;BA)",
		},
		{
			name:    "skip_SY_duplicate",
			userSID: "SY",
			want:    "D:P(A;;GA;;;SY)(A;;GA;;;BA)",
		},
		{
			name:    "skip_BA_duplicate",
			userSID: "BA",
			want:    "D:P(A;;GA;;;SY)(A;;GA;;;BA)",
		},
		{
			name:    "user_sid",
			userSID: "S-1-5-21-1111111111-2222222222-3333333333-1001",
			want:    "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;S-1-5-21-1111111111-2222222222-3333333333-1001)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildPipeSDDL(tc.userSID)
			if got != tc.want {
				t.Fatalf("BuildPipeSDDL(%q) = %q, want %q", tc.userSID, got, tc.want)
			}
		})
	}

	if PipeName != `\\.\pipe\AntigravityWatchdog` {
		t.Fatalf("PipeName = %q, want %q", PipeName, `\\.\pipe\AntigravityWatchdog`)
	}
}

func currentUserSID(t *testing.T) string {
	t.Helper()
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser: %v", err)
	}
	return tu.User.Sid.String()
}

func testPipeSDDLForCurrentProcess(t *testing.T, userSID string) string {
	t.Helper()
	sddl := BuildPipeSDDL(userSID)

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

func TestPipeRoundTripWithSDDL(t *testing.T) {
	sid := currentUserSID(t)
	prodSDDL := BuildPipeSDDL(sid)
	if !strings.Contains(prodSDDL, "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;"+sid+")") {
		t.Fatalf("unexpected SDDL %q", prodSDDL)
	}
	sddl := testPipeSDDLForCurrentProcess(t, sid)

	pipeName := fmt.Sprintf(`\\.\pipe\ag-watchdog-test-%d`, os.Getpid())

	st := state.Default()
	st.GlobalState = state.StateDegraded

	ln, err := ListenOn(pipeName, sddl, func(msg Message) Reply {
		switch msg.Op {
		case OpHookEvent:
			if msg.Hook == nil || msg.Hook.ToolCall == nil {
				return Reply{OK: false, Error: "missing hook or toolCall"}
			}
			return Reply{
				OK:       true,
				Decision: DecisionForceAsk,
				Reason:   "repeated tool " + msg.Hook.ToolCall.Name,
			}
		case OpProbeReport:
			if msg.Probe == nil {
				return Reply{OK: false, Error: "missing probe"}
			}
			return Reply{OK: true}
		case OpStatus:
			return Reply{OK: true, State: &st}
		case OpTrip:
			return Reply{OK: true, TripID: "trip-manual-1"}
		case OpUnlock:
			return Reply{OK: true}
		case OpResumeConversation:
			if msg.ConversationID == "" || !msg.GrantExtraBudget {
				return Reply{OK: false, Error: "invalid resume payload"}
			}
			return Reply{OK: true}
		default:
			return Reply{OK: false, Error: "unknown op"}
		}
	})
	if err != nil {
		t.Fatalf("ListenOn: %v", err)
	}
	defer ln.Close()

	// hook_event
	reply, err := Call(pipeName, Message{
		Op: OpHookEvent,
		Hook: &HookPayload{
			HookEventName:  "PreToolUse",
			ConversationID: "conv-1",
			StepIdx:        3,
			ToolCall: &ToolCall{
				ID:   "call-1",
				Name: "run_command",
				Args: map[string]any{"command": "echo hi"},
			},
		},
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("Call hook_event: %v", err)
	}
	if !reply.OK || reply.Decision != DecisionForceAsk || !strings.Contains(reply.Reason, "run_command") {
		t.Fatalf("unexpected hook_event reply: %+v", reply)
	}

	// probe_report
	reply, err = Call(pipeName, Message{
		Op: OpProbeReport,
		Probe: &ProbeReport{
			Reachable:    false,
			ErrorSummary: "tls timeout",
			CheckedAt:    "2026-11-28T10:00:00Z",
			Source:       "tray",
		},
	}, 500*time.Millisecond)
	if err != nil || !reply.OK {
		t.Fatalf("Call probe_report: reply=%+v err=%v", reply, err)
	}

	// status
	reply, err = Call(pipeName, Message{Op: OpStatus}, 500*time.Millisecond)
	if err != nil || !reply.OK || reply.State == nil || reply.State.GlobalState != state.StateDegraded {
		t.Fatalf("Call status: reply=%+v err=%v", reply, err)
	}

	// trip
	reply, err = Call(pipeName, Message{Op: OpTrip, Reason: "manual stop"}, 500*time.Millisecond)
	if err != nil || !reply.OK || reply.TripID != "trip-manual-1" {
		t.Fatalf("Call trip: reply=%+v err=%v", reply, err)
	}

	// unlock
	reply, err = Call(pipeName, Message{Op: OpUnlock}, 500*time.Millisecond)
	if err != nil || !reply.OK {
		t.Fatalf("Call unlock: reply=%+v err=%v", reply, err)
	}

	// resume_conversation
	reply, err = Call(pipeName, Message{
		Op:               OpResumeConversation,
		ConversationID:   "conv-1",
		GrantExtraBudget: true,
	}, 500*time.Millisecond)
	if err != nil || !reply.OK {
		t.Fatalf("Call resume_conversation: reply=%+v err=%v", reply, err)
	}
}

func TestPipeCallOfflineAndTimeout(t *testing.T) {
	missingPipe := fmt.Sprintf(`\\.\pipe\ag-watchdog-missing-%d`, os.Getpid())
	if _, err := Call(missingPipe, Message{Op: OpStatus}, 100*time.Millisecond); err == nil {
		t.Fatal("expected error calling non-existent pipe")
	}

	sid := currentUserSID(t)
	slowPipe := fmt.Sprintf(`\\.\pipe\ag-watchdog-slow-%d`, os.Getpid())
	ln, err := ListenOn(slowPipe, testPipeSDDLForCurrentProcess(t, sid), func(msg Message) Reply {
		time.Sleep(250 * time.Millisecond)
		return Reply{OK: true}
	})
	if err != nil {
		t.Fatalf("ListenOn slowPipe: %v", err)
	}
	defer ln.Close()

	start := time.Now()
	if _, err := Call(slowPipe, Message{Op: OpStatus}, 40*time.Millisecond); err == nil {
		t.Fatal("expected timeout error from slow pipe")
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}

func TestHookPayloadJSON(t *testing.T) {
	raw := `{
		"hookEventName": "Stop",
		"conversationId": "conv-abc",
		"transcriptPath": "C:\\Users\\alice\\.gemini\\transcript.jsonl",
		"workspacePaths": ["d:\\work"],
		"modelName": "gemini-3",
		"lastUserInput": "hello",
		"cwd": "d:\\work",
		"invocationNum": 4,
		"initialNumSteps": 10,
		"stepIdx": 12,
		"toolCall": {"id": "tc-1", "name": "read_file", "args": {"Path": "foo.go"}},
		"executionNum": 2,
		"terminationReason": "TERMINAL_CUSTOM_HOOK",
		"error": {"code": 503, "message": "unavailable"},
		"fullyIdle": true,
		"continuationActive": false
	}`
	var p HookPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("Unmarshal HookPayload: %v", err)
	}
	if p.HookEventName != "Stop" || p.ConversationID != "conv-abc" || p.InvocationNum != 4 ||
		p.InitialNumSteps != 10 || p.StepIdx != 12 || p.ExecutionNum != 2 ||
		p.TerminationReason != "TERMINAL_CUSTOM_HOOK" || !p.FullyIdle || p.ContinuationActive {
		t.Fatalf("unexpected decoded payload: %+v", p)
	}
	if p.ToolCall == nil || p.ToolCall.ID != "tc-1" || p.ToolCall.Name != "read_file" || p.ToolCall.Args["Path"] != "foo.go" {
		t.Fatalf("unexpected decoded toolCall: %+v", p.ToolCall)
	}
	if len(p.WorkspacePaths) != 1 || p.WorkspacePaths[0] != `d:\work` {
		t.Fatalf("unexpected workspacePaths: %+v", p.WorkspacePaths)
	}
	if p.Error == nil {
		t.Fatal("expected non-nil Error")
	}
}
