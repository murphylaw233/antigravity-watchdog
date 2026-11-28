package engine

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
)

// SignalSource identifies which detection channel produced a FaultSignal.
type SignalSource string

const (
	ChannelTranscript     SignalSource = "transcript"
	ChannelProbeEdge      SignalSource = "probe_edge"
	ChannelProbeSustained SignalSource = "probe_sustained"
	ChannelProcNet        SignalSource = "procnet"
)

// FaultKind classifies a fault signal into Domain A (network) or Domain B (fatal).
type FaultKind string

const (
	FaultNetwork    FaultKind = "NETWORK_FAULT"
	FaultFatalAuth  FaultKind = "FATAL_AUTH"
	FaultFatalQuota FaultKind = "FATAL_QUOTA"
)

// Trip categories recorded in state.json and incident snapshots (Spec 8.3).
const (
	CategoryNetworkRecurrence  = "NETWORK_RECURRENCE"
	CategoryNetworkConsecutive = "NETWORK_CONSECUTIVE"
	CategoryFatalAuth          = "FATAL_AUTH"
	CategoryFatalQuota         = "FATAL_QUOTA"
	CategoryManualEmergency    = "MANUAL_EMERGENCY"
)

var globalTripSeq atomic.Uint64

// FaultSignal represents a normalized fault observation from any detection channel.
type FaultSignal struct {
	Source     SignalSource
	Kind       FaultKind
	ConvID     string
	AttemptNum int
	Message    string
	At         time.Time
}

// BreakerTransition describes the state change (or latch/coalesce outcome) of a breaker call.
type BreakerTransition struct {
	From      state.GlobalState
	To        state.GlobalState
	Changed   bool
	Coalesced bool
	Category  string
	Reason    string
	TripID    string
	StartedAt time.Time
	TrippedAt time.Time
	Faults    []state.FaultRecord
}

// BreakerSnapshot exposes the current persisted-compatible status of NetworkBreaker.
type BreakerSnapshot struct {
	State         state.GlobalState
	TripID        string
	TripCategory  string
	TripReason    string
	TrippedAt     time.Time
	DegradedSince time.Time
	RecentFaults  []state.FaultRecord
}

type faultEntry struct {
	at  time.Time
	rec state.FaultRecord
}

// NetworkBreaker implements Domain A (sliding-window network fault tolerance with cross-channel
// coalescing) and Domain B (zero-tolerance fatal auth/quota latching).
type NetworkBreaker struct {
	mu  sync.Mutex
	cfg config.NetworkBreakerConfig

	state        state.GlobalState
	tripID       string
	tripCategory string
	tripReason   string
	trippedAt    time.Time

	degradedSince        time.Time
	lastAcceptedAt       time.Time
	lastFaultAt          time.Time
	hasSuccessInDegraded bool

	shortFaults    []faultEntry
	consecFaults   []faultEntry
	recentFaults   []state.FaultRecord
	convSeen       map[string]bool
	convMaxAttempt map[string]int
	convLastAt     map[string]time.Time
}

// NewNetworkBreaker constructs a NetworkBreaker initialized to NORMAL.
func NewNetworkBreaker(cfg config.NetworkBreakerConfig) *NetworkBreaker {
	return &NetworkBreaker{
		cfg:            cfg,
		state:          state.StateNormal,
		convSeen:       make(map[string]bool),
		convMaxAttempt: make(map[string]int),
		convLastAt:     make(map[string]time.Time),
	}
}

// State returns the current GlobalState.
func (b *NetworkBreaker) State() state.GlobalState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// Snapshot returns a thread-safe copy of the breaker state and recent faults.
func (b *NetworkBreaker) Snapshot() BreakerSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return BreakerSnapshot{
		State:         b.state,
		TripID:        b.tripID,
		TripCategory:  b.tripCategory,
		TripReason:    b.tripReason,
		TrippedAt:     b.trippedAt,
		DegradedSince: b.degradedSince,
		RecentFaults:  copyFaults(b.recentFaults),
	}
}

// RestoreState initializes the breaker from a persisted state.State on service startup.
// TRIPPED states remain strictly latched until an explicit Unlock call.
func (b *NetworkBreaker) RestoreState(st state.State) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.resetTransientLocked()
	b.tripID = ""
	b.tripCategory = ""
	b.tripReason = ""
	b.trippedAt = time.Time{}

	switch st.GlobalState {
	case state.StateTripped:
		b.state = state.StateTripped
		b.tripID = st.TripID
		b.tripCategory = st.TripCategory
		b.tripReason = st.TripReason
		if parsed, err := time.Parse(time.RFC3339Nano, st.TrippedAt); err == nil {
			b.trippedAt = parsed.UTC()
		}
		b.recentFaults = copyFaults(st.RecentFaults)
	case state.StateDegraded:
		b.state = state.StateDegraded
		b.recentFaults = copyFaults(st.RecentFaults)
		for _, rec := range st.RecentFaults {
			if parsed, err := time.Parse(time.RFC3339Nano, rec.At); err == nil {
				ts := parsed.UTC()
				entry := faultEntry{at: ts, rec: rec}
				b.shortFaults = append(b.shortFaults, entry)
				b.consecFaults = append(b.consecFaults, entry)
				if b.degradedSince.IsZero() || ts.Before(b.degradedSince) {
					b.degradedSince = ts
				}
				if ts.After(b.lastFaultAt) {
					b.lastFaultAt = ts
					b.lastAcceptedAt = ts
				}
			}
		}
	default:
		b.state = state.StateNormal
	}
}

// OnFault processes a fault signal from Domain A or Domain B.
func (b *NetworkBreaker) OnFault(sig FaultSignal) BreakerTransition {
	at := normalizeTime(sig.At)

	b.mu.Lock()
	defer b.mu.Unlock()

	from := b.state
	if from == state.StateTripped {
		return BreakerTransition{
			From:      state.StateTripped,
			To:        state.StateTripped,
			Category:  b.tripCategory,
			Reason:    b.tripReason,
			TripID:    b.tripID,
			StartedAt: b.degradedSince,
			TrippedAt: b.trippedAt,
			Faults:    copyFaults(b.recentFaults),
		}
	}

	switch sig.Kind {
	case FaultFatalAuth:
		rec := toFaultRecord(sig, CategoryFatalAuth, at)
		refNow := maxTime(at, b.lastFaultAt)
		b.appendRecentFaultLocked(rec, at, refNow, true)
		reason := nonEmptyOrDefault(sig.Message, "fatal authentication error")
		return b.tripLocked(from, CategoryFatalAuth, reason, refNow)

	case FaultFatalQuota:
		rec := toFaultRecord(sig, CategoryFatalQuota, at)
		refNow := maxTime(at, b.lastFaultAt)
		b.appendRecentFaultLocked(rec, at, refNow, true)
		reason := nonEmptyOrDefault(sig.Message, "fatal quota exhausted")
		return b.tripLocked(from, CategoryFatalQuota, reason, refNow)

	case FaultNetwork:
		return b.handleNetworkFaultLocked(from, sig, at)

	default:
		return BreakerTransition{
			From:   from,
			To:     from,
			Faults: copyFaults(b.recentFaults),
		}
	}
}

func (b *NetworkBreaker) handleNetworkFaultLocked(from state.GlobalState, sig FaultSignal, at time.Time) BreakerTransition {
	coalesceDur := time.Duration(b.cfg.FaultCoalesceSec) * time.Second
	inCoalesce := false
	if coalesceDur > 0 && !b.lastAcceptedAt.IsZero() {
		delta := at.Sub(b.lastAcceptedAt)
		if delta < 0 {
			delta = -delta
		}
		inCoalesce = delta < coalesceDur
	}

	bypass := sig.Source == ChannelProbeSustained ||
		(sig.ConvID != "" && sig.AttemptNum >= 2 && b.convSeen[sig.ConvID] && sig.AttemptNum > b.convMaxAttempt[sig.ConvID])

	if sig.ConvID != "" {
		lastConvAt := b.convLastAt[sig.ConvID]
		switch {
		case !b.convSeen[sig.ConvID]:
			b.convSeen[sig.ConvID] = true
			b.convMaxAttempt[sig.ConvID] = sig.AttemptNum
			b.convLastAt[sig.ConvID] = at
		case at.Before(lastConvAt):
			// Out-of-order delayed event: never let an older event lower a higher attempt watermark.
			if sig.AttemptNum > b.convMaxAttempt[sig.ConvID] {
				b.convMaxAttempt[sig.ConvID] = sig.AttemptNum
			}
		case sig.AttemptNum > b.convMaxAttempt[sig.ConvID]:
			b.convMaxAttempt[sig.ConvID] = sig.AttemptNum
			b.convLastAt[sig.ConvID] = at
		case sig.AttemptNum == 1 && (coalesceDur <= 0 || at.Sub(lastConvAt) >= coalesceDur):
			// A newer attempt=1 outside the coalesce window starts a fresh retry sequence on this conversation.
			b.convMaxAttempt[sig.ConvID] = 1
			b.convLastAt[sig.ConvID] = at
		}
	}

	if inCoalesce && !bypass {
		return BreakerTransition{
			From:      from,
			To:        from,
			Coalesced: true,
			Reason:    sig.Message,
			StartedAt: b.degradedSince,
			Faults:    copyFaults(b.recentFaults),
		}
	}

	if b.lastAcceptedAt.IsZero() || at.After(b.lastAcceptedAt) {
		b.lastAcceptedAt = at
	}
	if b.lastFaultAt.IsZero() || at.After(b.lastFaultAt) {
		b.lastFaultAt = at
	}
	b.hasSuccessInDegraded = false
	if b.degradedSince.IsZero() || at.Before(b.degradedSince) {
		b.degradedSince = at
	}

	refNow := maxTime(at, b.lastFaultAt)
	rec := toFaultRecord(sig, string(FaultNetwork), at)
	entry := faultEntry{at: at, rec: rec}

	shortWin := time.Duration(b.cfg.ShortWindowSec) * time.Second
	consecWin := time.Duration(b.cfg.ConsecutiveWindowSec) * time.Second

	b.shortFaults = pruneFaultEntries(b.shortFaults, refNow, shortWin)
	if shortWin <= 0 || refNow.Sub(at) < shortWin {
		b.shortFaults = append(b.shortFaults, entry)
	}
	b.consecFaults = pruneFaultEntries(b.consecFaults, refNow, consecWin)
	if consecWin <= 0 || refNow.Sub(at) < consecWin {
		b.consecFaults = append(b.consecFaults, entry)
	}
	b.appendRecentFaultLocked(rec, at, refNow, false)

	if b.cfg.ShortWindowMaxFaults > 0 && len(b.shortFaults) >= b.cfg.ShortWindowMaxFaults {
		reason := fmt.Sprintf("%d network faults within %ds", len(b.shortFaults), b.cfg.ShortWindowSec)
		if sig.Message != "" {
			reason = reason + ": " + sig.Message
		}
		return b.tripLocked(from, CategoryNetworkRecurrence, reason, refNow)
	}

	if b.cfg.ConsecutiveMaxFaults > 0 && len(b.consecFaults) >= b.cfg.ConsecutiveMaxFaults {
		reason := fmt.Sprintf("%d consecutive network faults within %ds", len(b.consecFaults), b.cfg.ConsecutiveWindowSec)
		if sig.Message != "" {
			reason = reason + ": " + sig.Message
		}
		return b.tripLocked(from, CategoryNetworkConsecutive, reason, refNow)
	}

	b.state = state.StateDegraded
	return BreakerTransition{
		From:      from,
		To:        state.StateDegraded,
		Changed:   from != state.StateDegraded,
		Reason:    sig.Message,
		StartedAt: b.degradedSince,
		Faults:    copyFaults(b.recentFaults),
	}
}

// OnSuccessTurn records a successful planner response. It resets consecutive faults
// (preserving the short recurrence window) and heals DEGRADED -> NORMAL if the quiet
// period has elapsed. Once TRIPPED, it never auto-unlocks.
func (b *NetworkBreaker) OnSuccessTurn(at time.Time) BreakerTransition {
	at = normalizeTime(at)

	b.mu.Lock()
	defer b.mu.Unlock()

	from := b.state
	if from == state.StateTripped {
		return BreakerTransition{
			From:      state.StateTripped,
			To:        state.StateTripped,
			Category:  b.tripCategory,
			Reason:    b.tripReason,
			TripID:    b.tripID,
			StartedAt: b.degradedSince,
			TrippedAt: b.trippedAt,
			Faults:    copyFaults(b.recentFaults),
		}
	}

	b.consecFaults = nil

	if from == state.StateDegraded {
		b.hasSuccessInDegraded = true
		healQuiet := time.Duration(b.cfg.HealQuietSec) * time.Second
		if !b.lastFaultAt.IsZero() && at.Sub(b.lastFaultAt) >= healQuiet {
			return b.healLocked("quiet period elapsed with successful turn")
		}
	}

	return BreakerTransition{
		From:      from,
		To:        from,
		StartedAt: b.degradedSince,
		Faults:    copyFaults(b.recentFaults),
	}
}

// Tick evaluates time-based DEGRADED -> NORMAL self-healing. It never unlocks TRIPPED.
func (b *NetworkBreaker) Tick(now time.Time) BreakerTransition {
	now = normalizeTime(now)

	b.mu.Lock()
	defer b.mu.Unlock()

	from := b.state
	if from == state.StateTripped {
		return BreakerTransition{
			From:      state.StateTripped,
			To:        state.StateTripped,
			Category:  b.tripCategory,
			Reason:    b.tripReason,
			TripID:    b.tripID,
			StartedAt: b.degradedSince,
			TrippedAt: b.trippedAt,
			Faults:    copyFaults(b.recentFaults),
		}
	}

	if from == state.StateDegraded && b.hasSuccessInDegraded && !b.lastFaultAt.IsZero() {
		healQuiet := time.Duration(b.cfg.HealQuietSec) * time.Second
		if now.Sub(b.lastFaultAt) >= healQuiet {
			return b.healLocked("quiet period elapsed with prior successful turn")
		}
	}

	return BreakerTransition{
		From:      from,
		To:        from,
		StartedAt: b.degradedSince,
		Faults:    copyFaults(b.recentFaults),
	}
}

// ForceTrip immediately latches the breaker into TRIPPED (e.g., manual emergency stop).
func (b *NetworkBreaker) ForceTrip(category, reason string, at time.Time) {
	at = normalizeTime(at)

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state == state.StateTripped {
		return
	}
	cat := nonEmptyOrDefault(category, CategoryManualEmergency)
	msg := nonEmptyOrDefault(reason, "manual emergency trip")
	b.tripLocked(b.state, cat, msg, at)
}

// Unlock explicitly clears a TRIPPED latch and resets all fault windows back to NORMAL.
func (b *NetworkBreaker) Unlock(at time.Time) {
	_ = normalizeTime(at)

	b.mu.Lock()
	defer b.mu.Unlock()

	b.state = state.StateNormal
	b.tripID = ""
	b.tripCategory = ""
	b.tripReason = ""
	b.trippedAt = time.Time{}
	b.resetTransientLocked()
}

func (b *NetworkBreaker) tripLocked(from state.GlobalState, category, reason string, at time.Time) BreakerTransition {
	b.state = state.StateTripped
	b.tripCategory = category
	b.tripReason = reason
	b.trippedAt = at
	b.tripID = nextTripID(at)
	if b.degradedSince.IsZero() {
		b.degradedSince = at
	}
	return BreakerTransition{
		From:      from,
		To:        state.StateTripped,
		Changed:   from != state.StateTripped,
		Category:  b.tripCategory,
		Reason:    b.tripReason,
		TripID:    b.tripID,
		StartedAt: b.degradedSince,
		TrippedAt: b.trippedAt,
		Faults:    copyFaults(b.recentFaults),
	}
}

func (b *NetworkBreaker) healLocked(reason string) BreakerTransition {
	b.state = state.StateNormal
	b.resetTransientLocked()
	return BreakerTransition{
		From:    state.StateDegraded,
		To:      state.StateNormal,
		Changed: true,
		Reason:  reason,
	}
}

func (b *NetworkBreaker) resetTransientLocked() {
	b.degradedSince = time.Time{}
	b.lastAcceptedAt = time.Time{}
	b.lastFaultAt = time.Time{}
	b.hasSuccessInDegraded = false
	b.shortFaults = nil
	b.consecFaults = nil
	b.recentFaults = nil
	clear(b.convSeen)
	clear(b.convMaxAttempt)
	clear(b.convLastAt)
}

func (b *NetworkBreaker) appendRecentFaultLocked(rec state.FaultRecord, recAt, refNow time.Time, alwaysAppend bool) {
	maxSec := b.cfg.ConsecutiveWindowSec
	if b.cfg.ShortWindowSec > maxSec {
		maxSec = b.cfg.ShortWindowSec
	}
	maxWin := time.Duration(maxSec) * time.Second

	filtered := b.recentFaults[:0]
	for _, r := range b.recentFaults {
		if parsed, err := time.Parse(time.RFC3339Nano, r.At); err == nil {
			if maxWin <= 0 || refNow.Sub(parsed) < maxWin {
				filtered = append(filtered, r)
			}
		}
	}
	if alwaysAppend || maxWin <= 0 || refNow.Sub(recAt) < maxWin {
		filtered = append(filtered, rec)
	}
	b.recentFaults = filtered
}

func pruneFaultEntries(entries []faultEntry, refNow time.Time, window time.Duration) []faultEntry {
	if window <= 0 {
		return nil
	}
	kept := entries[:0]
	for _, e := range entries {
		if refNow.Sub(e.at) < window {
			kept = append(kept, e)
		}
	}
	return kept
}

func maxTime(a, b time.Time) time.Time {
	if b.IsZero() || (!a.IsZero() && a.After(b)) {
		return a
	}
	return b
}

func toFaultRecord(sig FaultSignal, category string, at time.Time) state.FaultRecord {
	return state.FaultRecord{
		At:             at.UTC().Format(time.RFC3339),
		Source:         string(sig.Source),
		Category:       category,
		ConversationID: sig.ConvID,
		AttemptNum:     sig.AttemptNum,
		Message:        sig.Message,
	}
}

func copyFaults(src []state.FaultRecord) []state.FaultRecord {
	if len(src) == 0 {
		return nil
	}
	out := make([]state.FaultRecord, len(src))
	copy(out, src)
	return out
}

func nextTripID(at time.Time) string {
	seq := globalTripSeq.Add(1)
	return fmt.Sprintf("trip-%s-%04d", at.UTC().Format("20060102T150405Z"), seq)
}

func normalizeTime(at time.Time) time.Time {
	if at.IsZero() {
		return time.Now().UTC()
	}
	return at.UTC()
}

func nonEmptyOrDefault(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}
