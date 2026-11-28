package state

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// IncidentEvidence captures the signals that led to a global circuit-breaker trip.
type IncidentEvidence struct {
	Faults            []FaultRecord `json:"faults"`
	ProbeFailCount    int           `json:"probe_fail_count"`
	ProbeErrors       []string      `json:"probe_errors"`
	InFlightSilentSec float64       `json:"in_flight_silent_sec"`
	SocketChurnCount  int           `json:"socket_churn_count"`
}

// AffectedConversation records an active conversation affected when a trip occurred.
type AffectedConversation struct {
	ConversationID string `json:"conversation_id"`
	LastStepIndex  int    `json:"last_step_index"`
	TranscriptPath string `json:"transcript_path"`
}

// IncidentActions summarizes the braking actions executed during the trip.
type IncidentActions struct {
	Stage1HookLatched    bool `json:"stage1_hook_latched"`
	Stage2WFPEnabled     bool `json:"stage2_wfp_enabled"`
	DisconnectedTCPCount int  `json:"disconnected_tcp_count"`
}

// Incident represents a persisted trip snapshot under incidents/<ts>_<trip_id>.json.
type Incident struct {
	TripID                string                 `json:"trip_id"`
	StartedAt             string                 `json:"started_at"`
	TrippedAt             string                 `json:"tripped_at"`
	DurationSec           float64                `json:"duration_sec"`
	Category              string                 `json:"category"`
	TriggerReason         string                 `json:"trigger_reason"`
	Evidence              IncidentEvidence       `json:"evidence"`
	AffectedConversations []AffectedConversation `json:"affected_conversations"`
	ActionsTaken          IncidentActions        `json:"actions_taken"`
	UnlockedAt            string                 `json:"unlocked_at"`
	UnlockActor           string                 `json:"unlock_actor"`
}

func (inc *Incident) normalize() {
	if inc.Evidence.Faults == nil {
		inc.Evidence.Faults = []FaultRecord{}
	}
	if inc.Evidence.ProbeErrors == nil {
		inc.Evidence.ProbeErrors = []string{}
	}
	if inc.AffectedConversations == nil {
		inc.AffectedConversations = []AffectedConversation{}
	}
}

// WriteIncident atomically writes an incident snapshot to <dir>/<ts>_<trip_id>.json
// and returns the full file path.
func WriteIncident(dir string, inc Incident) (string, error) {
	inc.normalize()

	ts := time.Now().UTC()
	if inc.TrippedAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, inc.TrippedAt); err == nil {
			ts = parsed.UTC()
		}
	}

	tripID := sanitizeFilenameComponent(inc.TripID)
	if tripID == "" {
		tripID = "unknown"
	}

	filename := fmt.Sprintf("%s_%s.json", ts.Format("20060102T150405Z"), tripID)
	fullPath := filepath.Join(dir, filename)

	if err := SaveIncidentAtomic(fullPath, inc); err != nil {
		return "", err
	}
	return fullPath, nil
}

// LoadIncident reads and parses an incident snapshot using Windows shared-read flags,
// stripping any optional leading UTF-8 BOM.
func LoadIncident(path string) (Incident, error) {
	data, err := readFileShared(path)
	if err != nil {
		return Incident{}, fmt.Errorf("read incident %q: %w", path, err)
	}
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	var inc Incident
	if err := json.Unmarshal(data, &inc); err != nil {
		return Incident{}, fmt.Errorf("parse incident %q: %w", path, err)
	}
	inc.normalize()
	return inc, nil
}

// SaveIncidentAtomic normalizes and atomically writes inc to path.
func SaveIncidentAtomic(path string, inc Incident) error {
	inc.normalize()
	data, err := json.MarshalIndent(inc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal incident: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data)
}

// MarkIncidentUnlocked reads an existing incident snapshot and atomically records
// the unlock timestamp and actor.
func MarkIncidentUnlocked(path, actor string, unlockedAt time.Time) error {
	inc, err := LoadIncident(path)
	if err != nil {
		return err
	}
	inc.UnlockedAt = unlockedAt.UTC().Format(time.RFC3339)
	inc.UnlockActor = actor
	return SaveIncidentAtomic(path, inc)
}

func sanitizeFilenameComponent(s string) string {
	replacer := strings.NewReplacer(
		"\\", "_",
		"/", "_",
		":", "_",
		"*", "_",
		"?", "_",
		"\"", "_",
		"<", "_",
		">", "_",
		"|", "_",
	)
	return strings.TrimSpace(replacer.Replace(s))
}
