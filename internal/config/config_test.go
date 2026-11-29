package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConfigDefaultMatchesSpec(t *testing.T) {
	cfg := Default(`C:\Users\alice`, "S-1-5-21-1000")

	if cfg.Version != 1 {
		t.Fatalf("expected version=1, got %d", cfg.Version)
	}
	if cfg.UserProfile != `C:\Users\alice` {
		t.Fatalf("unexpected user_profile: %q", cfg.UserProfile)
	}
	if cfg.UserSID != "S-1-5-21-1000" {
		t.Fatalf("unexpected user_sid: %q", cfg.UserSID)
	}
	expectedGemini := filepath.Join(`C:\Users\alice`, ".gemini")
	if cfg.GeminiRoot != expectedGemini {
		t.Fatalf("expected gemini_root=%q, got %q", expectedGemini, cfg.GeminiRoot)
	}
	if cfg.AntigravityServerExeName != "language_server.exe" {
		t.Fatalf("unexpected antigravity_server_exe_name: %q", cfg.AntigravityServerExeName)
	}

	if len(cfg.Probe.Endpoints) != 2 ||
		cfg.Probe.Endpoints[0] != "https://generativelanguage.googleapis.com" ||
		cfg.Probe.Endpoints[1] != "https://antigravity.google" {
		t.Fatalf("unexpected probe endpoints: %#v", cfg.Probe.Endpoints)
	}
	if cfg.Probe.ActiveIntervalSec != 8 || cfg.Probe.IdleIntervalSec != 60 || cfg.Probe.TimeoutSec != 6 {
		t.Fatalf("unexpected probe intervals: %+v", cfg.Probe)
	}

	nb := cfg.NetworkBreaker
	if nb.FaultCoalesceSec != 10 {
		t.Errorf("expected fault_coalesce_sec=10, got %d", nb.FaultCoalesceSec)
	}
	if nb.ProbeSustainedFailCount != 3 {
		t.Errorf("expected probe_sustained_fail_count=3, got %d", nb.ProbeSustainedFailCount)
	}
	if nb.ShortWindowSec != 120 {
		t.Errorf("expected short_window_sec=120, got %d", nb.ShortWindowSec)
	}
	if nb.ShortWindowMaxFaults != 2 {
		t.Errorf("expected short_window_max_faults=2, got %d", nb.ShortWindowMaxFaults)
	}
	if nb.ConsecutiveWindowSec != 300 {
		t.Errorf("expected consecutive_window_sec=300, got %d", nb.ConsecutiveWindowSec)
	}
	if nb.ConsecutiveMaxFaults != 3 {
		t.Errorf("expected consecutive_max_faults=3, got %d", nb.ConsecutiveMaxFaults)
	}
	if nb.HealQuietSec != 120 {
		t.Errorf("expected heal_quiet_sec=120, got %d", nb.HealQuietSec)
	}
	if nb.InFlightStallSec != 90 {
		t.Errorf("expected in_flight_stall_sec=90, got %d", nb.InFlightStallSec)
	}
	if nb.SocketChurnWindowSec != 30 {
		t.Errorf("expected socket_churn_window_sec=30, got %d", nb.SocketChurnWindowSec)
	}
	if nb.SocketChurnThreshold != 4 {
		t.Errorf("expected socket_churn_threshold=4, got %d", nb.SocketChurnThreshold)
	}
	if nb.WFPEscalationDelaySec != 2 {
		t.Errorf("expected wfp_escalation_delay_sec=2, got %d", nb.WFPEscalationDelaySec)
	}

	bg := cfg.BehaviorGuard
	if bg.Enabled {
		t.Errorf("expected behavior_guard.enabled=false by default")
	}
	if bg.RepeatToolWarnCount != 0 || bg.RepeatToolWarnWindowSec != 60 {
		t.Errorf("unexpected repeat tool warn config: %+v", bg)
	}
	if bg.RepeatToolAskCount != 10 || bg.RepeatToolAskWindowSec != 300 {
		t.Errorf("unexpected repeat tool ask config: %+v", bg)
	}
	if bg.NoProgressWarnMin != 15 || bg.NoProgressPauseMin != 25 {
		t.Errorf("unexpected no-progress config: %+v", bg)
	}
	if bg.BudgetMaxActiveMin != 45 || bg.BudgetMaxInvocations != 80 {
		t.Errorf("unexpected active/invocation budget config: %+v", bg)
	}
	if bg.BudgetMaxTotalTokens != 50000000 {
		t.Errorf("expected budget_max_total_tokens=50000000, got %d", bg.BudgetMaxTotalTokens)
	}
	if bg.BudgetMaxUncachedTokens != 5000000 {
		t.Errorf("expected budget_max_uncached_tokens=5000000, got %d", bg.BudgetMaxUncachedTokens)
	}
	if bg.BudgetExtendRatio != 0.5 {
		t.Errorf("expected budget_extend_ratio=0.5, got %v", bg.BudgetExtendRatio)
	}
}

func TestConfigSaveAtomicAndLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	want := Default(`C:\Users\alice`, "S-1-5-21-1000")
	want.NetworkBreaker.ShortWindowMaxFaults = 3
	want.BehaviorGuard.IgnoredRepeatTools = []string{"manage_task", "read_file"}
	if err := SaveAtomic(path, want); err != nil {
		t.Fatalf("SaveAtomic failed: %v", err)
	}

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if got.NetworkBreaker.ShortWindowMaxFaults != 3 {
		t.Fatalf("expected short_window_max_faults=3, got %d", got.NetworkBreaker.ShortWindowMaxFaults)
	}
	if len(got.BehaviorGuard.IgnoredRepeatTools) != 2 ||
		got.BehaviorGuard.IgnoredRepeatTools[0] != "manage_task" ||
		got.BehaviorGuard.IgnoredRepeatTools[1] != "read_file" {
		t.Fatalf("unexpected ignored_repeat_tools after round-trip: %+v", got.BehaviorGuard.IgnoredRepeatTools)
	}
	if got.UserSID != want.UserSID || got.GeminiRoot != want.GeminiRoot {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", got, want)
	}
}

func TestConfigLoadInvalidReturnsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing.json")
	if _, err := Load(path); err == nil {
		t.Fatal("expected error for missing config file")
	}
}

func TestConfigLoadWithUTF8BOM(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	want := Default(`C:\Users\alice`, "S-1-5-21-1000")
	if err := SaveAtomic(path, want); err != nil {
		t.Fatalf("SaveAtomic failed: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	withBOM := append([]byte{0xEF, 0xBB, 0xBF}, raw...)
	if err := os.WriteFile(path, withBOM, 0o644); err != nil {
		t.Fatalf("WriteFile with BOM failed: %v", err)
	}

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load with UTF-8 BOM failed: %v", err)
	}
	if got.UserProfile != want.UserProfile || got.UserSID != want.UserSID {
		t.Fatalf("BOM config mismatch: got %+v, want %+v", got, want)
	}
}
