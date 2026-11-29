package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const CurrentSchemaVersion = 1

// GlobalState represents the watchdog's overall circuit-breaker state.
type GlobalState string

const (
	StateNormal   GlobalState = "NORMAL"
	StateDegraded GlobalState = "DEGRADED"
	StateTripped  GlobalState = "TRIPPED"
)

// Valid reports whether s is a recognized GlobalState value.
func (s GlobalState) Valid() bool {
	switch s {
	case StateNormal, StateDegraded, StateTripped:
		return true
	default:
		return false
	}
}

// InFlightConversation tracks an active conversation turn.
type InFlightConversation struct {
	StartedAt      string `json:"started_at"`
	TranscriptPath string `json:"transcript_path"`
	Label          string `json:"label,omitempty"`
}

// PausedConversation tracks a conversation paused by Domain C behavioral guardrails.
type PausedConversation struct {
	Reason   string `json:"reason"`
	PausedAt string `json:"paused_at"`
	Label    string `json:"label,omitempty"`
}

// AlertPreferences stores runtime mute and ignore rules for Domain C behavioral alerts.
// Global network/auth/quota circuit-breaker alerts are never muted.
type AlertPreferences struct {
	BehaviorGuardEnabled *bool             `json:"behavior_guard_enabled,omitempty"`
	MuteBehaviorAlerts   bool              `json:"mute_behavior_alerts,omitempty"`
	IgnoredTools         []string          `json:"ignored_tools,omitempty"`
	IgnoredConversations map[string]string `json:"ignored_conversations,omitempty"`
}

// ToolAlertSummary identifies the most recent repeat-tool alert for tray quick-ignore actions.
type ToolAlertSummary struct {
	ConversationID string `json:"conversation_id,omitempty"`
	Label          string `json:"label,omitempty"`
	ToolName       string `json:"tool_name,omitempty"`
	Count          int    `json:"count,omitempty"`
	Reason         string `json:"reason,omitempty"`
	At             string `json:"at,omitempty"`
}

// ConversationOverride stores per-conversation budget extensions and no-progress resets.
type ConversationOverride struct {
	ExtraActiveMin      float64 `json:"extra_active_min"`
	ExtraInvocations    int     `json:"extra_invocations"`
	ExtraTotalTokens    int64   `json:"extra_total_tokens"`
	ExtraUncachedTokens int64   `json:"extra_uncached_tokens"`
	NoProgressResetAt   string  `json:"no_progress_reset_at"`
}

// FaultRecord records a fault event contributing to the sliding-window breaker.
type FaultRecord struct {
	At             string `json:"at"`
	Source         string `json:"source"`
	Category       string `json:"category"`
	ConversationID string `json:"conversation_id"`
	AttemptNum     int    `json:"attempt_num"`
	Message        string `json:"message"`
}

// State holds the persisted watchdog latch and conversation status in state.json.
type State struct {
	SchemaVersion         int                             `json:"schema_version"`
	GlobalState           GlobalState                     `json:"global_state"`
	WFPGateActive         bool                            `json:"wfp_gate_active"`
	TripID                string                          `json:"trip_id"`
	TripCategory          string                          `json:"trip_category"`
	TripReason            string                          `json:"trip_reason"`
	TrippedAt             string                          `json:"tripped_at"`
	InFlightConversations map[string]InFlightConversation `json:"in_flight_conversations"`
	PausedConversations   map[string]PausedConversation   `json:"paused_conversations"`
	ConversationOverrides map[string]ConversationOverride `json:"conversation_overrides"`
	BehaviorGuardActive   bool                            `json:"behavior_guard_active"`
	AlertPreferences      AlertPreferences                `json:"alert_preferences,omitempty"`
	LastToolAlert         *ToolAlertSummary               `json:"last_tool_alert,omitempty"`
	RecentFaults          []FaultRecord                   `json:"recent_faults"`
	UpdatedAt             string                          `json:"updated_at"`
}

// Default returns an initialized NORMAL State with non-nil maps and slices.
func Default() State {
	return State{
		SchemaVersion:         CurrentSchemaVersion,
		GlobalState:           StateNormal,
		InFlightConversations: make(map[string]InFlightConversation),
		PausedConversations:   make(map[string]PausedConversation),
		ConversationOverrides: make(map[string]ConversationOverride),
		RecentFaults:          []FaultRecord{},
		UpdatedAt:             time.Now().UTC().Format(time.RFC3339),
	}
}

func (s *State) normalize() {
	if s.SchemaVersion == 0 {
		s.SchemaVersion = CurrentSchemaVersion
	}
	if s.InFlightConversations == nil {
		s.InFlightConversations = make(map[string]InFlightConversation)
	}
	if s.PausedConversations == nil {
		s.PausedConversations = make(map[string]PausedConversation)
	}
	if s.ConversationOverrides == nil {
		s.ConversationOverrides = make(map[string]ConversationOverride)
	}
	if s.RecentFaults == nil {
		s.RecentFaults = []FaultRecord{}
	}
}

// Load reads and validates state.json using Windows shared-read flags so concurrent
// atomic replacements do not cause sharing violations.
func Load(path string) (State, error) {
	data, err := readFileShared(path)
	if err != nil {
		return State{}, fmt.Errorf("read state %q: %w", path, err)
	}
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return State{}, fmt.Errorf("parse state %q: %w", path, err)
	}
	if !st.GlobalState.Valid() {
		return State{}, fmt.Errorf("invalid global_state %q in %q", st.GlobalState, path)
	}
	st.normalize()
	return st, nil
}

// SaveAtomic persists st atomically using a same-directory temporary file,
// FlushFileBuffers, and MoveFileExW (MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH).
func SaveAtomic(path string, st State) error {
	if !st.GlobalState.Valid() {
		return fmt.Errorf("invalid global_state %q", st.GlobalState)
	}
	st.normalize()
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data)
}

func readFileShared(path string) ([]byte, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(handle), path)
	defer f.Close()
	return io.ReadAll(f)
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %q: %w", dir, err)
	}

	tmpFile, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := windows.FlushFileBuffers(windows.Handle(tmpFile.Fd())); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("flush temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	fromPtr, err := windows.UTF16PtrFromString(tmpPath)
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}

	const flags = windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH
	var moveErr error
	for attempt := 0; attempt < 10; attempt++ {
		moveErr = windows.MoveFileEx(fromPtr, toPtr, flags)
		if moveErr == nil {
			cleanup = false
			return nil
		}
		if errors.Is(moveErr, windows.ERROR_SHARING_VIOLATION) || errors.Is(moveErr, windows.ERROR_ACCESS_DENIED) {
			if err := renamePosixFallback(tmpPath, path); err == nil {
				cleanup = false
				return nil
			}
			time.Sleep(time.Millisecond)
			continue
		}
		break
	}
	return fmt.Errorf("atomic replace %q: %w", path, moveErr)
}

func renamePosixFallback(srcPath, dstPath string) error {
	absDst, err := filepath.Abs(dstPath)
	if err != nil {
		return err
	}
	srcPtr, err := windows.UTF16PtrFromString(srcPath)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(
		srcPtr,
		windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)

	dstUTF16, err := windows.UTF16FromString(absDst)
	if err != nil {
		return err
	}
	// Strip trailing NUL because FileNameLength is the byte length without NUL.
	nameWords := dstUTF16[:len(dstUTF16)-1]
	if len(nameWords) == 0 {
		return errors.New("empty destination path")
	}
	nameBytesLen := uint32(len(nameWords) * 2)

	// FILE_RENAME_INFO on amd64:
	// [0..4): Flags (uint32)
	// [4..8): padding
	// [8..16): RootDirectory (HANDLE)
	// [16..20): FileNameLength (uint32)
	// [20..): FileName ([]uint16)
	const headerSize = 20
	buf := make([]byte, headerSize+int(nameBytesLen))
	const (
		fileRenameReplaceIfExists = 0x00000001
		fileRenamePosixSemantics  = 0x00000002
	)
	*(*uint32)(unsafe.Pointer(&buf[0])) = fileRenameReplaceIfExists | fileRenamePosixSemantics
	*(*uint32)(unsafe.Pointer(&buf[16])) = nameBytesLen
	dstBytes := unsafe.Slice((*byte)(unsafe.Pointer(&nameWords[0])), int(nameBytesLen))
	copy(buf[headerSize:], dstBytes)

	return windows.SetFileInformationByHandle(h, windows.FileRenameInfoEx, &buf[0], uint32(len(buf)))
}
