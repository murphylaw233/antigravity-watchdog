package ipc

import (
	"strings"

	"github.com/murphylaw233/antigravity-watchdog/internal/state"
)

// PipeName is the canonical Windows named pipe endpoint hosted by ag-watchdog.exe.
const PipeName = `\\.\pipe\AntigravityWatchdog`

// IPC message operations supported over the named pipe.
const (
	OpHookEvent          = "hook_event"
	OpProbeReport        = "probe_report"
	OpStatus             = "status"
	OpTrip               = "trip"
	OpUnlock             = "unlock"
	OpResumeConversation = "resume_conversation"
	OpUpdateAlertPrefs   = "update_alert_prefs"
)

// Decision values returned in Reply.Decision.
// Note: Antigravity PreToolUse hooks require "decision":"allow" to pass through cleanly;
// turn/session hooks (PreInvocation/PostInvocation/SessionStart/Stop) use "{}".
const (
	DecisionAllow     = "allow"
	DecisionDeny      = "deny"
	DecisionForceAsk  = "force_ask"
	DecisionTerminate = "terminate"
)

// ToolCall describes the tool invocation payload provided on PreToolUse hooks.
type ToolCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name,omitempty"`
	Args map[string]any `json:"args,omitempty"`
}

// HookPayload matches the canonical camelCase stdin JSON schema injected by Antigravity hooks (Spec 5.1).
type HookPayload struct {
	HookEventName      string    `json:"hookEventName"`
	ConversationID     string    `json:"conversationId,omitempty"`
	TranscriptPath     string    `json:"transcriptPath,omitempty"`
	WorkspacePaths     []string  `json:"workspacePaths,omitempty"`
	ModelName          string    `json:"modelName,omitempty"`
	LastUserInput      string    `json:"lastUserInput,omitempty"`
	Cwd                string    `json:"cwd,omitempty"`
	InvocationNum      int       `json:"invocationNum,omitempty"`
	InitialNumSteps    int       `json:"initialNumSteps,omitempty"`
	StepIdx            int       `json:"stepIdx,omitempty"`
	ToolCall           *ToolCall `json:"toolCall,omitempty"`
	ExecutionNum       int       `json:"executionNum,omitempty"`
	TerminationReason  string    `json:"terminationReason,omitempty"`
	Error              any       `json:"error,omitempty"`
	FullyIdle          bool      `json:"fullyIdle,omitempty"`
	ContinuationActive bool      `json:"continuationActive,omitempty"`
}

// ProbeReport carries an active HTTPS/TLS upstream probe result from the user-session tray or service fallback.
type ProbeReport struct {
	Reachable    bool   `json:"reachable"`
	ErrorSummary string `json:"error_summary,omitempty"`
	CheckedAt    string `json:"checked_at,omitempty"`
	Source       string `json:"source,omitempty"`
}

// ToastAlert represents a coordinator notification event relayed to the user-session tray.
type ToastAlert struct {
	ID             uint64 `json:"id"`
	Level          string `json:"level"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	CreatedAt      string `json:"created_at"`
	Metric         string `json:"metric,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
	ConvLabel      string `json:"conv_label,omitempty"`
	ToolName       string `json:"tool_name,omitempty"`
}

// AlertPrefUpdate mutates runtime Domain C mute, ignore, or enabled preferences via OpUpdateAlertPrefs.
type AlertPrefUpdate struct {
	Action         string `json:"action"` // "toggle_mute", "set_mute", "ignore_tool", "unignore_tool", "ignore_conv", "unignore_conv", "toggle_behavior_guard", "set_behavior_guard", "clear_all"
	Mute           bool   `json:"mute,omitempty"`
	Enabled        bool   `json:"enabled,omitempty"`
	ToolName       string `json:"tool_name,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
	Label          string `json:"label,omitempty"`
}

// Message is the single-line JSON request envelope sent over the named pipe.
type Message struct {
	Op               string           `json:"op"`
	Hook             *HookPayload     `json:"hook,omitempty"`
	Probe            *ProbeReport     `json:"probe,omitempty"`
	Reason           string           `json:"reason,omitempty"`
	ConversationID   string           `json:"conversation_id,omitempty"`
	GrantExtraBudget bool             `json:"grant_extra_budget,omitempty"`
	SinceAlertID     uint64           `json:"since_alert_id,omitempty"`
	AlertPref        *AlertPrefUpdate `json:"alert_pref,omitempty"`
}

// Reply is the single-line JSON response envelope returned by the named pipe server.
type Reply struct {
	OK             bool         `json:"ok"`
	Decision       string       `json:"decision,omitempty"`
	SuppressInject bool         `json:"suppress_inject,omitempty"`
	Reason         string       `json:"reason,omitempty"`
	UserMessage   string       `json:"user_message,omitempty"`
	State         *state.State `json:"state,omitempty"`
	Error         string       `json:"error,omitempty"`
	TripID        string       `json:"trip_id,omitempty"`
	Alerts        []ToastAlert `json:"alerts,omitempty"`
	LatestAlertID uint64       `json:"latest_alert_id,omitempty"`
}

// BuildPipeSDDL constructs a protected DACL granting Generic All to SYSTEM,
// Built-in Administrators, and optionally the target interactive user's SID.
func BuildPipeSDDL(userSID string) string {
	const base = "D:P(A;;GA;;;SY)(A;;GA;;;BA)"
	sid := strings.TrimSpace(userSID)
	if sid == "" || strings.EqualFold(sid, "SY") || strings.EqualFold(sid, "BA") {
		return base
	}
	return base + "(A;;GA;;;" + sid + ")"
}
