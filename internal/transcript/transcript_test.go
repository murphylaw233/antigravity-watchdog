package transcript

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClassifyHistoricalSamples(t *testing.T) {
	tests := []struct {
		name          string
		convID        string
		raw           string
		wantKind      EventKind
		wantAttempt   int
		wantStepIndex int
		wantModel     string
		wantInput     int64
		wantOutput    int64
		wantCacheRead int64
		wantTotal     int64
		wantUncached  int64
		wantRawType   string
	}{
		// 503 retry storm attempts 1..6 (Spec 2.3 & 5.2)
		{
			name:          "503_attempt_1",
			convID:        "conv-storm",
			raw:           `{"step_index":12,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-11-24T08:00:00Z","error":"API error (attempt 1): UNAVAILABLE (code 503): No capacity available for model gemini-2.5-pro on the server"}`,
			wantKind:      KindNetworkFault,
			wantAttempt:   1,
			wantStepIndex: 12,
			wantRawType:   "ERROR_MESSAGE",
		},
		{
			name:          "503_attempt_2",
			convID:        "conv-storm",
			raw:           `{"step_index":12,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-11-24T08:00:06Z","error":"API error (attempt 2): UNAVAILABLE (code 503): No capacity available for model gemini-2.5-pro on the server"}`,
			wantKind:      KindNetworkFault,
			wantAttempt:   2,
			wantStepIndex: 12,
			wantRawType:   "ERROR_MESSAGE",
		},
		{
			name:          "503_attempt_3",
			convID:        "conv-storm",
			raw:           `{"step_index":12,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-11-24T08:00:15Z","error":"API error (attempt 3): UNAVAILABLE (code 503): No capacity available for model gemini-2.5-pro on the server"}`,
			wantKind:      KindNetworkFault,
			wantAttempt:   3,
			wantStepIndex: 12,
			wantRawType:   "ERROR_MESSAGE",
		},
		{
			name:          "503_attempt_4",
			convID:        "conv-storm",
			raw:           `{"step_index":12,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-11-24T08:00:33Z","error":"API error (attempt 4): UNAVAILABLE (code 503): No capacity available for model gemini-2.5-pro on the server"}`,
			wantKind:      KindNetworkFault,
			wantAttempt:   4,
			wantStepIndex: 12,
			wantRawType:   "ERROR_MESSAGE",
		},
		{
			name:          "503_attempt_5",
			convID:        "conv-storm",
			raw:           `{"step_index":12,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-11-24T08:00:54Z","error":"API error (attempt 5): UNAVAILABLE (code 503): No capacity available for model gemini-2.5-pro on the server"}`,
			wantKind:      KindNetworkFault,
			wantAttempt:   5,
			wantStepIndex: 12,
			wantRawType:   "ERROR_MESSAGE",
		},
		{
			name:          "503_attempt_6",
			convID:        "conv-storm",
			raw:           `{"step_index":12,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-11-24T08:01:50Z","error":"API error (attempt 6): UNAVAILABLE (code 503): No capacity available for model gemini-2.5-pro on the server"}`,
			wantKind:      KindNetworkFault,
			wantAttempt:   6,
			wantStepIndex: 12,
			wantRawType:   "ERROR_MESSAGE",
		},
		{
			name:          "stream_interrupted",
			convID:        "conv-stream",
			raw:           `{"step_index":4,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-11-24T08:02:00Z","error":"The stream was interrupted. Please continue the task you were working on."}`,
			wantKind:      KindNetworkFault,
			wantAttempt:   0,
			wantStepIndex: 4,
			wantRawType:   "ERROR_MESSAGE",
		},
		{
			name:        "network_other_keywords",
			convID:      "conv-net",
			raw:         `{"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"Post \"https://generativelanguage.googleapis.com\": read tcp 198.18.0.1:12345->198.18.0.2:443: wsarecv: connection reset by peer"}`,
			wantKind:    KindNetworkFault,
			wantAttempt: 0,
			wantRawType: "ERROR_MESSAGE",
		},
		{
			name:        "network_tls_handshake_timeout",
			convID:      "conv-net",
			raw:         `{"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"net/http: TLS handshake timeout"}`,
			wantKind:    KindNetworkFault,
			wantRawType: "ERROR_MESSAGE",
		},
		{
			name:        "network_unexpected_eof",
			convID:      "conv-net",
			raw:         `{"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"stream error: unexpected EOF"}`,
			wantKind:    KindNetworkFault,
			wantRawType: "ERROR_MESSAGE",
		},
		{
			name:          "fatal_auth_unauthenticated_401",
			convID:        "conv-auth",
			raw:           `{"step_index":2,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-11-24T08:03:00Z","error":"API error: UNAUTHENTICATED (code 401): Request had invalid authentication credentials."}`,
			wantKind:      KindFatalAuth,
			wantStepIndex: 2,
			wantRawType:   "ERROR_MESSAGE",
		},
		{
			name:        "fatal_auth_permission_denied_403",
			convID:      "conv-auth",
			raw:         `{"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"PERMISSION_DENIED (code 403): login required"}`,
			wantKind:    KindFatalAuth,
			wantRawType: "ERROR_MESSAGE",
		},
		{
			name:          "fatal_quota_resource_exhausted_429",
			convID:        "conv-quota",
			raw:           `{"step_index":8,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-11-24T08:04:00Z","error":"API error: RESOURCE_EXHAUSTED (code 429): Quota exceeded for quota metric."}`,
			wantKind:      KindFatalQuota,
			wantStepIndex: 8,
			wantRawType:   "ERROR_MESSAGE",
		},
		{
			name:        "fatal_quota_usage_limit",
			convID:      "conv-quota",
			raw:         `{"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"rate limit exceeded: usage limit reached"}`,
			wantKind:    KindFatalQuota,
			wantRawType: "ERROR_MESSAGE",
		},
		{
			name:          "self_watchdog_ignored",
			convID:        "conv-self",
			raw:           `{"step_index":9,"source":"SYSTEM_SDK","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-11-24T08:05:00Z","error":"[Watchdog 已熔断 | ID:trip-123] 原因：网络连续故障。"}`,
			wantKind:      KindIgnoreSelf,
			wantStepIndex: 9,
			wantRawType:   "ERROR_MESSAGE",
		},
		{
			name:          "non_network_generic_tool_error",
			convID:        "conv-tool",
			raw:           `{"step_index":5,"source":"MODEL","type":"GENERIC","status":"ERROR","created_at":"2026-11-24T08:06:00Z","content":"Encountered error in step execution: file does not exist"}`,
			wantKind:      KindNonNetworkExcluded,
			wantStepIndex: 5,
			wantRawType:   "GENERIC",
		},
		{
			name:          "non_network_malformed_function_call_excluded_before_network",
			convID:        "conv-malformed",
			raw:           `{"step_index":7,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-11-24T08:07:00Z","error":"Your previous response contained an improperly formatted function call: Malformed function call near UNAVAILABLE code 503 EOF"}`,
			wantKind:      KindNonNetworkExcluded,
			wantStepIndex: 7,
			wantRawType:   "ERROR_MESSAGE",
		},
		{
			name:          "non_network_improperly_formatted_function_call_in_content",
			convID:        "conv-malformed-2",
			raw:           `{"step_index":8,"source":"MODEL","type":"GENERIC","status":"DONE","content":"Your previous response contained an improperly formatted function call: missing brace"}`,
			wantKind:      KindNonNetworkExcluded,
			wantStepIndex: 8,
			wantRawType:   "GENERIC",
		},
		{
			name:          "success_planner_response_top_level_fields",
			convID:        "conv-ok",
			raw:           `{"step_index":42,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-24T08:08:00Z","model":"gemini-2.5-pro","input_tokens":12500,"output_tokens":840,"cache_read_tokens":98000}`,
			wantKind:      KindSuccessTurn,
			wantStepIndex: 42,
			wantModel:     "gemini-2.5-pro",
			wantInput:     12500,
			wantOutput:    840,
			wantCacheRead: 98000,
			wantTotal:     111340,
			wantUncached:  13340,
			wantRawType:   "PLANNER_RESPONSE",
		},
		{
			name:          "success_planner_response_mentioning_malformed_function_call",
			convID:        "conv-ok-prose",
			raw:           `{"step_index":43,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-24T08:08:30Z","model":"gemini-2.5-pro","content":"I fixed the issue where the tool returned Malformed function call or improperly formatted function call.","input_tokens":5000,"output_tokens":300,"cache_read_tokens":20000}`,
			wantKind:      KindSuccessTurn,
			wantStepIndex: 43,
			wantModel:     "gemini-2.5-pro",
			wantInput:     5000,
			wantOutput:    300,
			wantCacheRead: 20000,
			wantTotal:     25300,
			wantUncached:  5300,
			wantRawType:   "PLANNER_RESPONSE",
		},
		{
			name:          "other_user_input",
			convID:        "conv-other",
			raw:           `{"step_index":1,"source":"USER","type":"USER_INPUT","status":"DONE","created_at":"2026-11-24T08:09:00Z","content":"please fix the bug"}`,
			wantKind:      KindOther,
			wantStepIndex: 1,
			wantRawType:   "USER_INPUT",
		},
		{
			name:          "other_user_input_mentioning_malformed_function_call",
			convID:        "conv-other-prose",
			raw:           `{"step_index":2,"source":"USER","type":"USER_INPUT","status":"DONE","created_at":"2026-11-24T08:09:30Z","content":"Why did I see Malformed function call in my logs?"}`,
			wantKind:      KindOther,
			wantStepIndex: 2,
			wantRawType:   "USER_INPUT",
		},
		{
			name:          "other_word_thereof_does_not_match_eof",
			convID:        "conv-other",
			raw:           `{"step_index":3,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"unknown issue in part thereof"}`,
			wantKind:      KindOther,
			wantStepIndex: 3,
			wantRawType:   "ERROR_MESSAGE",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ev, err := ClassifyLine(tc.convID, []byte(tc.raw))
			if err != nil {
				t.Fatalf("ClassifyLine unexpected error: %v", err)
			}
			if ev.Kind != tc.wantKind {
				t.Errorf("Kind = %q, want %q", ev.Kind, tc.wantKind)
			}
			if ev.ConversationID != tc.convID {
				t.Errorf("ConversationID = %q, want %q", ev.ConversationID, tc.convID)
			}
			if ev.AttemptNum != tc.wantAttempt {
				t.Errorf("AttemptNum = %d, want %d", ev.AttemptNum, tc.wantAttempt)
			}
			if ev.StepIndex != tc.wantStepIndex {
				t.Errorf("StepIndex = %d, want %d", ev.StepIndex, tc.wantStepIndex)
			}
			if tc.wantModel != "" && ev.Model != tc.wantModel {
				t.Errorf("Model = %q, want %q", ev.Model, tc.wantModel)
			}
			if ev.InputTokens != tc.wantInput {
				t.Errorf("InputTokens = %d, want %d", ev.InputTokens, tc.wantInput)
			}
			if ev.OutputTokens != tc.wantOutput {
				t.Errorf("OutputTokens = %d, want %d", ev.OutputTokens, tc.wantOutput)
			}
			if ev.CacheReadTokens != tc.wantCacheRead {
				t.Errorf("CacheReadTokens = %d, want %d", ev.CacheReadTokens, tc.wantCacheRead)
			}
			if tc.wantTotal != 0 && ev.TotalTokens() != tc.wantTotal {
				t.Errorf("TotalTokens() = %d, want %d", ev.TotalTokens(), tc.wantTotal)
			}
			if tc.wantUncached != 0 && ev.UncachedTokens() != tc.wantUncached {
				t.Errorf("UncachedTokens() = %d, want %d", ev.UncachedTokens(), tc.wantUncached)
			}
			if ev.RawType != tc.wantRawType {
				t.Errorf("RawType = %q, want %q", ev.RawType, tc.wantRawType)
			}
		})
	}

	if _, err := ClassifyLine("conv-bad", []byte(`{not-json`)); err == nil {
		t.Fatal("expected error for malformed JSON, got nil")
	}
}

func TestTailerPartialLineAndTruncateReset(t *testing.T) {
	brainRoot := filepath.Join(t.TempDir(), "brain")

	activeConv := "conv-active"
	activePath := filepath.Join(brainRoot, activeConv, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(activePath), 0o755); err != nil {
		t.Fatalf("mkdir active: %v", err)
	}

	staleConv := "conv-stale"
	stalePath := filepath.Join(brainRoot, staleConv, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(stalePath), 0o755); err != nil {
		t.Fatalf("mkdir stale: %v", err)
	}

	// Write a stale transcript modified 15 minutes ago; ScanActiveFiles must ignore it.
	staleLine := `{"step_index":1,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"API error (attempt 1): UNAVAILABLE (code 503)"}` + "\n"
	if err := os.WriteFile(stalePath, []byte(staleLine), 0o644); err != nil {
		t.Fatalf("write stale: %v", err)
	}
	now := time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)
	staleTime := now.Add(-15 * time.Minute)
	if err := os.Chtimes(stalePath, staleTime, staleTime); err != nil {
		t.Fatalf("chtimes stale: %v", err)
	}

	// Write an incomplete line (no trailing '\n') into the active transcript.
	partial := `{"step_index":10,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"API error (attempt 2): UNAVAILABLE`
	if err := os.WriteFile(activePath, []byte(partial), 0o644); err != nil {
		t.Fatalf("write partial: %v", err)
	}
	activeTime := now.Add(-2 * time.Minute)
	if err := os.Chtimes(activePath, activeTime, activeTime); err != nil {
		t.Fatalf("chtimes active: %v", err)
	}

	tailer := NewTailer(brainRoot)
	if err := tailer.ScanActiveFiles(now); err != nil {
		t.Fatalf("ScanActiveFiles: %v", err)
	}

	// 1. Partial line without newline: Poll must return 0 events and nil error.
	events, err := tailer.Poll()
	if err != nil {
		t.Fatalf("Poll on partial line failed: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("expected 0 events on partial line, got %d: %+v", len(events), events)
	}

	// 2. Complete the partial line with trailing '\n'.
	f, err := os.OpenFile(activePath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open active for append: %v", err)
	}
	rest := " (code 503): retry\"}\n"
	if _, err := f.WriteString(rest); err != nil {
		_ = f.Close()
		t.Fatalf("append rest: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close append: %v", err)
	}

	events, err = tailer.Poll()
	if err != nil {
		t.Fatalf("Poll after completing line failed: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 event after completing line, got %d", len(events))
	}
	if events[0].ConversationID != activeConv || events[0].Kind != KindNetworkFault || events[0].AttemptNum != 2 {
		t.Fatalf("unexpected event: %+v", events[0])
	}

	// 3. Truncate and rewrite with a smaller file -> offset must reset to 0 and read new line.
	newLine := `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","input_tokens":10,"output_tokens":5,"cache_read_tokens":20}` + "\n"
	if len(newLine) >= len(partial)+len(rest) {
		t.Fatalf("test setup invalid: newLine (%d) must be smaller than old content (%d)", len(newLine), len(partial)+len(rest))
	}
	if err := os.WriteFile(activePath, []byte(newLine), 0o644); err != nil {
		t.Fatalf("truncate & rewrite: %v", err)
	}

	events, err = tailer.Poll()
	if err != nil {
		t.Fatalf("Poll after truncate failed: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 event after truncate reset, got %d", len(events))
	}
	if events[0].Kind != KindSuccessTurn || events[0].InputTokens != 10 || events[0].OutputTokens != 5 || events[0].CacheReadTokens != 20 {
		t.Fatalf("unexpected truncated event: %+v", events[0])
	}

	// Verify RegisterFile explicitly tracks a file even outside active scan window.
	explicitPath := filepath.Join(t.TempDir(), "explicit.jsonl")
	explicitLine := `{"step_index":3,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"RESOURCE_EXHAUSTED (code 429)"}` + "\n"
	if err := os.WriteFile(explicitPath, []byte(explicitLine), 0o644); err != nil {
		t.Fatalf("write explicit: %v", err)
	}
	tailer.RegisterFile("conv-explicit", explicitPath)
	events, err = tailer.Poll()
	if err != nil {
		t.Fatalf("Poll explicit failed: %v", err)
	}
	if len(events) != 1 || events[0].Kind != KindFatalQuota || events[0].ConversationID != "conv-explicit" {
		t.Fatalf("unexpected explicit event: %+v", events)
	}
}

func TestTailerPollScanThrottleAndSharedWrite(t *testing.T) {
	brainRoot := filepath.Join(t.TempDir(), "brain")
	curNow := time.Now().UTC()

	tailer := NewTailer(brainRoot)
	tailer.nowFn = func() time.Time { return curNow }

	// First Poll triggers scan (lastScan is zero).
	events, err := tailer.Poll()
	if err != nil {
		t.Fatalf("initial Poll failed: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("expected 0 events, got %d", len(events))
	}

	// Create a new active transcript file 2s later (< 5s throttle).
	convLate := "conv-late"
	latePath := filepath.Join(brainRoot, convLate, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(latePath), 0o755); err != nil {
		t.Fatalf("mkdir late: %v", err)
	}
	// Keep an open write handle on the file to verify shared-read does not fail.
	writer, err := os.OpenFile(latePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	defer writer.Close()

	if _, err := writer.WriteString(`{"step_index":1,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"The stream was interrupted."}` + "\n"); err != nil {
		t.Fatalf("write late: %v", err)
	}

	curNow = curNow.Add(2 * time.Second)
	events, err = tailer.Poll()
	if err != nil {
		t.Fatalf("Poll within 5s throttle failed: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("expected scan throttle to skip discovery at +2s, got %d events", len(events))
	}

	// Advance past 5s throttle -> ScanActiveFiles runs and discovers convLate while writer is still open.
	curNow = curNow.Add(4 * time.Second)
	events, err = tailer.Poll()
	if err != nil {
		t.Fatalf("Poll after 5s throttle failed: %v", err)
	}
	if len(events) != 1 || events[0].ConversationID != convLate || events[0].Kind != KindNetworkFault {
		t.Fatalf("expected 1 event from conv-late after throttle elapsed, got %+v", events)
	}
}

func TestClassifyLineAndTailerWithUTF8BOM(t *testing.T) {
	line := `{"step_index":9,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","input_tokens":100,"output_tokens":20,"cache_read_tokens":30}`
	ev, err := ClassifyLine("conv-bom", append([]byte{0xEF, 0xBB, 0xBF}, []byte(line)...))
	if err != nil {
		t.Fatalf("ClassifyLine with UTF-8 BOM failed: %v", err)
	}
	if ev.Kind != KindSuccessTurn || ev.StepIndex != 9 || ev.TotalTokens() != 150 || ev.UncachedTokens() != 120 {
		t.Fatalf("unexpected ClassifyLine BOM result: %+v", ev)
	}
	if _, err := ClassifyLine("conv-bom", []byte{0xEF, 0xBB, 0xBF, ' ', '\r'}); err == nil {
		t.Fatal("expected error for BOM-only empty transcript line")
	}

	tp := filepath.Join(t.TempDir(), "transcript.jsonl")
	bomFile := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"step_index":1,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"RESOURCE_EXHAUSTED"}`+"\n")...)
	if err := os.WriteFile(tp, bomFile, 0o644); err != nil {
		t.Fatalf("write BOM transcript: %v", err)
	}
	tailer := NewTailer("")
	tailer.RegisterFile("conv-bom-tail", tp)
	events, err := tailer.Poll()
	if err != nil {
		t.Fatalf("Tailer Poll BOM failed: %v", err)
	}
	if len(events) != 1 || events[0].Kind != KindFatalQuota {
		t.Fatalf("expected 1 KindFatalQuota from BOM transcript, got %+v", events)
	}
}
