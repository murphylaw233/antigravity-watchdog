package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// EventKind represents the classification of a single transcript.jsonl line.
type EventKind string

const (
	KindIgnoreSelf         EventKind = "IGNORE_SELF"
	KindFatalAuth          EventKind = "FATAL_AUTH"
	KindFatalQuota         EventKind = "FATAL_QUOTA"
	KindNetworkFault       EventKind = "NETWORK_FAULT"
	KindNonNetworkExcluded EventKind = "NON_NETWORK_EXCLUDED"
	KindSuccessTurn        EventKind = "SUCCESS_TURN"
	KindOther              EventKind = "OTHER"
)

// ParsedEvent is the normalized output of classifying one transcript.jsonl line.
type ParsedEvent struct {
	Kind            EventKind
	ConversationID  string
	StepIndex       int
	CreatedAt       time.Time
	Model           string
	InputTokens     int64
	OutputTokens    int64
	CacheReadTokens int64
	AttemptNum      int
	ErrorText       string
	RawType         string
}

// TotalTokens returns input + output + cache_read tokens.
func (e ParsedEvent) TotalTokens() int64 {
	return e.InputTokens + e.OutputTokens + e.CacheReadTokens
}

// UncachedTokens returns input + output tokens (excluding cache_read_tokens).
func (e ParsedEvent) UncachedTokens() int64 {
	return e.InputTokens + e.OutputTokens
}

type rawTranscriptLine struct {
	StepIndex       int    `json:"step_index"`
	Source          string `json:"source"`
	Type            string `json:"type"`
	Status          string `json:"status"`
	CreatedAt       string `json:"created_at"`
	Error           string `json:"error"`
	Content         string `json:"content"`
	Model           string `json:"model"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	CacheReadTokens int64  `json:"cache_read_tokens"`
}

var (
	malformedCallRe = regexp.MustCompile(`(?i)Malformed function call|improperly formatted function call`)
	fatalAuthRe     = regexp.MustCompile(`(?i)UNAUTHENTICATED|code 401|PERMISSION_DENIED|code 403|invalid_grant|token expired|login required`)
	fatalQuotaRe    = regexp.MustCompile(`(?i)RESOURCE_EXHAUSTED|code 429|quota|rate limit exceeded|usage limit`)
	networkFaultRe  = regexp.MustCompile(`API error \(attempt (\d+)\)|UNAVAILABLE|code 50[234]|DEADLINE_EXCEEDED|The stream was interrupted|connection reset|TLS handshake|i/o timeout|dial tcp|broken pipe|EOF`)
	attemptNumRe    = regexp.MustCompile(`API error \(attempt (\d+)\)`)
)

// ClassifyLine parses and classifies a single JSON line from transcript.jsonl
// according to Spec 5.2 rules.
func ClassifyLine(convID string, rawLine []byte) (ParsedEvent, error) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(rawLine, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return ParsedEvent{}, errors.New("empty transcript line")
	}

	var rec rawTranscriptLine
	if err := json.Unmarshal(trimmed, &rec); err != nil {
		return ParsedEvent{}, fmt.Errorf("parse transcript line: %w", err)
	}

	var createdAt time.Time
	if rec.CreatedAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, rec.CreatedAt); err == nil {
			createdAt = parsed
		}
	}

	errText := rec.Error
	if errText == "" && rec.Source == "MODEL" && rec.Type == "GENERIC" && rec.Status == "ERROR" {
		errText = rec.Content
	}

	ev := ParsedEvent{
		Kind:            KindOther,
		ConversationID:  convID,
		StepIndex:       rec.StepIndex,
		CreatedAt:       createdAt,
		Model:           rec.Model,
		InputTokens:     rec.InputTokens,
		OutputTokens:    rec.OutputTokens,
		CacheReadTokens: rec.CacheReadTokens,
		ErrorText:       errText,
		RawType:         rec.Type,
	}

	hasMalformedCall := malformedCallRe.MatchString(rec.Error) || malformedCallRe.MatchString(rec.Content)

	switch {
	case rec.Source == "SYSTEM_SDK" && strings.HasPrefix(rec.Error, "[Watchdog"):
		ev.Kind = KindIgnoreSelf

	case rec.Source == "MODEL" && rec.Type == "PLANNER_RESPONSE" && rec.Status == "DONE":
		ev.Kind = KindSuccessTurn

	case (rec.Source == "MODEL" && rec.Type == "GENERIC" && rec.Status == "ERROR") ||
		(hasMalformedCall && rec.Type != "USER_INPUT"):
		ev.Kind = KindNonNetworkExcluded
		if ev.ErrorText == "" {
			ev.ErrorText = rec.Content
		}

	case rec.Source == "SYSTEM" && rec.Type == "ERROR_MESSAGE":
		switch {
		case fatalAuthRe.MatchString(rec.Error):
			ev.Kind = KindFatalAuth
		case fatalQuotaRe.MatchString(rec.Error):
			ev.Kind = KindFatalQuota
		case networkFaultRe.MatchString(rec.Error):
			ev.Kind = KindNetworkFault
			if m := attemptNumRe.FindStringSubmatch(rec.Error); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil {
					ev.AttemptNum = n
				}
			}
		default:
			ev.Kind = KindOther
		}
	}

	return ev, nil
}
