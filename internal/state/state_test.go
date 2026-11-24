package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStateSaveAtomicConcurrentReads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	initState := Default()
	if err := SaveAtomic(path, initState); err != nil {
		t.Fatalf("initial SaveAtomic failed: %v", err)
	}

	const iterations = 200
	const readers = 4

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	stopReaders := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(stopReaders)
		for i := 0; i < iterations; i++ {
			st := Default()
			if i%2 == 0 {
				st.GlobalState = StateNormal
			} else {
				st.GlobalState = StateTripped
				st.WFPGateActive = true
				st.TripID = "trip-concurrent"
				st.TripCategory = "NETWORK_RECURRENCE"
				st.TripReason = "concurrent test trip"
				st.TrippedAt = "2026-11-24T08:00:00Z"
				st.InFlightConversations["conv-1"] = InFlightConversation{
					StartedAt:      "2026-11-24T07:59:00Z",
					TranscriptPath: `C:\Users\murph\.gemini\antigravity\brain\conv-1\.system_generated\logs\transcript.jsonl`,
				}
			}
			st.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			if err := SaveAtomic(path, st); err != nil {
				errCh <- err
				return
			}
		}
	}()

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					st, err := Load(path)
					if err != nil {
						errCh <- err
						return
					}
					if st.GlobalState != StateNormal && st.GlobalState != StateTripped {
						errCh <- os.ErrInvalid
						return
					}
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent atomic save/load error: %v", err)
	}
}

func TestStateLoadCorruptReturnsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	if err := os.WriteFile(path, []byte(`{"schema_version": 1, "global_state": "TRIP`), 0o644); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error when loading corrupt JSON, got nil")
	}
}

func TestWriteAndUnlockIncident(t *testing.T) {
	dir := t.TempDir()
	inc := Incident{
		TripID:        "trip-20261124-001",
		StartedAt:     "2026-11-24T08:00:00Z",
		TrippedAt:     "2026-11-24T08:01:30Z",
		DurationSec:   90,
		Category:      "NETWORK_RECURRENCE",
		TriggerReason: "120s 内发生 2 次网络故障",
		Evidence: IncidentEvidence{
			Faults: []FaultRecord{
				{
					At:             "2026-11-24T08:00:00Z",
					Source:         "transcript",
					Category:       "NETWORK_FAULT",
					ConversationID: "conv-1",
					AttemptNum:     1,
					Message:        "UNAVAILABLE (code 503)",
				},
			},
			ProbeFailCount:    2,
			ProbeErrors:       []string{"tls handshake timeout"},
			InFlightSilentSec: 12.5,
			SocketChurnCount:  3,
		},
		AffectedConversations: []AffectedConversation{
			{
				ConversationID: "conv-1",
				LastStepIndex:  42,
				TranscriptPath: `C:\Users\murph\.gemini\antigravity\brain\conv-1\.system_generated\logs\transcript.jsonl`,
			},
		},
		ActionsTaken: IncidentActions{
			Stage1HookLatched:    true,
			Stage2WFPEnabled:     true,
			DisconnectedTCPCount: 2,
		},
	}

	incPath, err := WriteIncident(dir, inc)
	if err != nil {
		t.Fatalf("WriteIncident failed: %v", err)
	}

	base := filepath.Base(incPath)
	if !strings.HasSuffix(base, "_trip-20261124-001.json") {
		t.Fatalf("expected <ts>_<trip_id>.json filename, got %q", base)
	}

	unlockTime := time.Date(2026, 11, 24, 8, 10, 0, 0, time.UTC)
	if err := MarkIncidentUnlocked(incPath, "murph (tray)", unlockTime); err != nil {
		t.Fatalf("MarkIncidentUnlocked failed: %v", err)
	}

	raw, err := os.ReadFile(incPath)
	if err != nil {
		t.Fatalf("read unlocked incident: %v", err)
	}
	var got Incident
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal unlocked incident: %v", err)
	}

	if got.TripID != inc.TripID {
		t.Errorf("trip_id mismatch: got %q, want %q", got.TripID, inc.TripID)
	}
	if got.UnlockedAt != "2026-11-24T08:10:00Z" {
		t.Errorf("unlocked_at mismatch: got %q", got.UnlockedAt)
	}
	if got.UnlockActor != "murph (tray)" {
		t.Errorf("unlock_actor mismatch: got %q", got.UnlockActor)
	}
}
