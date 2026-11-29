package config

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

const CurrentVersion = 1

// Config holds the watchdog configuration persisted to config.json.
type Config struct {
	Version                   int                  `json:"version"`
	UserProfile               string               `json:"user_profile"`
	UserSID                   string               `json:"user_sid"`
	GeminiRoot                string               `json:"gemini_root"`
	AntigravityServerExeName  string               `json:"antigravity_server_exe_name"`
	Probe                     ProbeConfig          `json:"probe"`
	NetworkBreaker            NetworkBreakerConfig `json:"network_breaker"`
	BehaviorGuard             BehaviorGuardConfig  `json:"behavior_guard"`
}

// ProbeConfig configures active upstream HTTPS/TLS reachability checks.
type ProbeConfig struct {
	Endpoints         []string `json:"endpoints"`
	ActiveIntervalSec int      `json:"active_interval_sec"`
	IdleIntervalSec   int      `json:"idle_interval_sec"`
	TimeoutSec        int      `json:"timeout_sec"`
}

// NetworkBreakerConfig configures Domain A network fault thresholds and escalation.
type NetworkBreakerConfig struct {
	FaultCoalesceSec        int `json:"fault_coalesce_sec"`
	ProbeSustainedFailCount int `json:"probe_sustained_fail_count"`
	ShortWindowSec          int `json:"short_window_sec"`
	ShortWindowMaxFaults    int `json:"short_window_max_faults"`
	ConsecutiveWindowSec    int `json:"consecutive_window_sec"`
	ConsecutiveMaxFaults    int `json:"consecutive_max_faults"`
	HealQuietSec            int `json:"heal_quiet_sec"`
	InFlightStallSec        int `json:"in_flight_stall_sec"`
	SocketChurnWindowSec    int `json:"socket_churn_window_sec"`
	SocketChurnThreshold    int `json:"socket_churn_threshold"`
	WFPEscalationDelaySec   int `json:"wfp_escalation_delay_sec"`
}

// BehaviorGuardConfig configures Domain C per-conversation behavioral guardrails.
type BehaviorGuardConfig struct {
	Enabled                 bool     `json:"enabled"`
	RepeatToolWarnCount     int      `json:"repeat_tool_warn_count"`
	RepeatToolWarnWindowSec int      `json:"repeat_tool_warn_window_sec"`
	RepeatToolAskCount      int      `json:"repeat_tool_ask_count"`
	RepeatToolAskWindowSec  int      `json:"repeat_tool_ask_window_sec"`
	IgnoredRepeatTools      []string `json:"ignored_repeat_tools,omitempty"`
	NoProgressWarnMin       int      `json:"no_progress_warn_min"`
	NoProgressPauseMin      int      `json:"no_progress_pause_min"`
	BudgetMaxActiveMin      int      `json:"budget_max_active_min"`
	BudgetMaxInvocations    int      `json:"budget_max_invocations"`
	BudgetMaxTotalTokens    int64    `json:"budget_max_total_tokens"`
	BudgetMaxUncachedTokens int64    `json:"budget_max_uncached_tokens"`
	BudgetExtendRatio       float64  `json:"budget_extend_ratio"`
}

// Default returns the specification-aligned default Config for the given user profile and SID.
func Default(userProfile, userSID string) Config {
	geminiRoot := ""
	if userProfile != "" {
		geminiRoot = filepath.Join(userProfile, ".gemini")
	}
	return Config{
		Version:                  CurrentVersion,
		UserProfile:              userProfile,
		UserSID:                  userSID,
		GeminiRoot:               geminiRoot,
		AntigravityServerExeName: "language_server.exe",
		Probe: ProbeConfig{
			Endpoints: []string{
				"https://generativelanguage.googleapis.com",
				"https://antigravity.google",
			},
			ActiveIntervalSec: 8,
			IdleIntervalSec:   60,
			TimeoutSec:        6,
		},
		NetworkBreaker: NetworkBreakerConfig{
			FaultCoalesceSec:        10,
			ProbeSustainedFailCount: 3,
			ShortWindowSec:          120,
			ShortWindowMaxFaults:    2,
			ConsecutiveWindowSec:    300,
			ConsecutiveMaxFaults:    3,
			HealQuietSec:            120,
			InFlightStallSec:        90,
			SocketChurnWindowSec:    30,
			SocketChurnThreshold:    4,
			WFPEscalationDelaySec:   2,
		},
		BehaviorGuard: BehaviorGuardConfig{
			Enabled:                 false,
			RepeatToolWarnCount:     0,
			RepeatToolWarnWindowSec: 60,
			RepeatToolAskCount:      10,
			RepeatToolAskWindowSec:  300,
			NoProgressWarnMin:       15,
			NoProgressPauseMin:      25,
			BudgetMaxActiveMin:      45,
			BudgetMaxInvocations:    80,
			BudgetMaxTotalTokens:    50000000,
			BudgetMaxUncachedTokens: 5000000,
			BudgetExtendRatio:       0.5,
		},
	}
}

// Validate checks that required fields and numeric bounds are valid.
func (c Config) Validate() error {
	if c.Version <= 0 {
		return fmt.Errorf("invalid config version: %d", c.Version)
	}
	if c.AntigravityServerExeName == "" {
		return errors.New("antigravity_server_exe_name must not be empty")
	}
	if c.Probe.ActiveIntervalSec < 0 || c.Probe.IdleIntervalSec < 0 || c.Probe.TimeoutSec < 0 {
		return errors.New("probe intervals must be non-negative")
	}
	if c.NetworkBreaker.ShortWindowSec <= 0 || c.NetworkBreaker.ShortWindowMaxFaults <= 0 {
		return errors.New("network_breaker short window settings must be positive")
	}
	if c.NetworkBreaker.ConsecutiveWindowSec <= 0 || c.NetworkBreaker.ConsecutiveMaxFaults <= 0 {
		return errors.New("network_breaker consecutive window settings must be positive")
	}
	if c.NetworkBreaker.FaultCoalesceSec < 0 || c.NetworkBreaker.WFPEscalationDelaySec < 0 {
		return errors.New("network_breaker coalesce and escalation delays must be non-negative")
	}
	if c.BehaviorGuard.BudgetMaxActiveMin < 0 || c.BehaviorGuard.BudgetMaxInvocations < 0 ||
		c.BehaviorGuard.BudgetMaxTotalTokens < 0 || c.BehaviorGuard.BudgetMaxUncachedTokens < 0 ||
		c.BehaviorGuard.BudgetExtendRatio < 0 {
		return errors.New("behavior_guard budget values must be non-negative")
	}
	return nil
}

// Load reads and validates a Config JSON file using Windows shared-read semantics.
func Load(path string) (Config, error) {
	data, err := readFileShared(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %q: %w", path, err)
	}
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %q: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("validate config %q: %w", path, err)
	}
	return cfg, nil
}

// SaveAtomic validates and atomically writes cfg to path using FlushFileBuffers + MoveFileExW.
func SaveAtomic(path string, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("validate config: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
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
	nameWords := dstUTF16[:len(dstUTF16)-1]
	if len(nameWords) == 0 {
		return errors.New("empty destination path")
	}
	nameBytesLen := uint32(len(nameWords) * 2)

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
