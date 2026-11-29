//go:build windows

package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/murphylaw233/antigravity-watchdog/internal/state"
)

func TestCLIHelpAndErrorHandling(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := runCLI([]string{"--help"}, &stdout, &stderr); err != nil {
		t.Fatalf("--help returned error: %v", err)
	}
	if !strings.Contains(stdout.String(), "Usage: ag-watchdog") || !strings.Contains(stdout.String(), "verify-wfp") {
		t.Fatalf("unexpected help output: %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := runCLI(nil, &stdout, &stderr); err == nil {
		t.Fatal("expected error for missing subcommand")
	}

	stdout.Reset()
	stderr.Reset()
	if err := runCLI([]string{"unknown-cmd"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for unknown subcommand")
	}
}

func TestCLIStatusOfflineFallback(t *testing.T) {
	dataDir := t.TempDir()
	unusedPipe := `\\.\pipe\ag-watchdog-nonexistent-cli-test`

	// Empty dataDir reports uninitialized cleanly without blocking.
	var stdout, stderr bytes.Buffer
	if err := runCLI([]string{"status", "--data-dir", dataDir, "--pipe", unusedPipe}, &stdout, &stderr); err != nil {
		t.Fatalf("status on empty dataDir returned error: %v", err)
	}
	if !strings.Contains(stdout.String(), "UNINITIALIZED") {
		t.Fatalf("expected UNINITIALIZED in status output, got %q", stdout.String())
	}

	// Populated state.json returns parsed state in both text and --json modes.
	st := state.Default()
	st.GlobalState = state.StateTripped
	st.TripID = "trip-cli-1"
	st.TripCategory = "FATAL_QUOTA"
	st.TripReason = "quota exhausted"
	if err := state.SaveAtomic(filepath.Join(dataDir, "state.json"), st); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if err := runCLI([]string{"status", "--data-dir", dataDir, "--pipe", unusedPipe, "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("status --json failed: %v", err)
	}
	var parsed statusJSONOutput
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal status --json: %v (%q)", err, stdout.String())
	}
	if parsed.Source != "state.json" || parsed.ServiceOnline || !parsed.StateFileExists || parsed.State == nil {
		t.Fatalf("unexpected JSON status payload: %+v", parsed)
	}
	if parsed.State.GlobalState != state.StateTripped || parsed.State.TripID != "trip-cli-1" {
		t.Fatalf("unexpected parsed state: %+v", parsed.State)
	}

	stdout.Reset()
	stderr.Reset()
	if err := runCLI([]string{"status", "--data-dir", dataDir, "--pipe", unusedPipe}, &stdout, &stderr); err != nil {
		t.Fatalf("status text failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "BehaviorGuard: disabled") {
		t.Fatalf("expected BehaviorGuard: disabled in status output, got %q", stdout.String())
	}
}

func TestCLIBehaviorCommandValidationAndOfflineStatus(t *testing.T) {
	dataDir := t.TempDir()
	unusedPipe := `\\.\pipe\ag-watchdog-nonexistent-behavior-test`

	st := state.Default()
	st.BehaviorGuardActive = true
	if err := state.SaveAtomic(filepath.Join(dataDir, "state.json"), st); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if err := runCLI([]string{"behavior", "status", "--data-dir", dataDir, "--pipe", unusedPipe}, &stdout, &stderr); err != nil {
		t.Fatalf("behavior status failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "BehaviorGuard: enabled") {
		t.Fatalf("unexpected behavior status output: %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := runCLI([]string{"behavior", "invalid-mode"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for unknown behavior action")
	}
}
