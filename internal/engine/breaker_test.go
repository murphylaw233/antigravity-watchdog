package engine

import (
	"testing"
	"time"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
)

func TestBreakerCoalesceAndAttemptBypass(t *testing.T) {
	cfg := config.Default("", "").NetworkBreaker
	t0 := time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)

	t.Run("transcript_then_probe_coalesces_then_attempt2_bypasses", func(t *testing.T) {
		b := NewNetworkBreaker(cfg)

		tr1 := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-1",
			AttemptNum: 1,
			Message:    "API error (attempt 1): UNAVAILABLE (code 503)",
			At:         t0,
		})
		if tr1.From != state.StateNormal || tr1.To != state.StateDegraded || !tr1.Changed || tr1.Coalesced {
			t.Fatalf("fault 1 transition = %+v, want NORMAL->DEGRADED changed non-coalesced", tr1)
		}

		// Channel 3 edge fail 2s later falls inside 10s coalesce window -> coalesced, stays DEGRADED.
		tr2 := b.OnFault(FaultSignal{
			Source:  ChannelProbeEdge,
			Kind:    FaultNetwork,
			Message: "probe edge fail",
			At:      t0.Add(2 * time.Second),
		})
		if tr2.To != state.StateDegraded || tr2.Changed || !tr2.Coalesced {
			t.Fatalf("fault 2 transition = %+v, want coalesced DEGRADED", tr2)
		}
		if b.State() != state.StateDegraded {
			t.Fatalf("state after coalesced fault = %s, want DEGRADED", b.State())
		}

		// Same conversation reports attempt 2 at +6s (still inside 10s coalesce window) -> bypasses & trips.
		tr3 := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-1",
			AttemptNum: 2,
			Message:    "API error (attempt 2): UNAVAILABLE (code 503)",
			At:         t0.Add(6 * time.Second),
		})
		if tr3.From != state.StateDegraded || tr3.To != state.StateTripped || !tr3.Changed || tr3.Coalesced {
			t.Fatalf("attempt 2 transition = %+v, want DEGRADED->TRIPPED non-coalesced", tr3)
		}
		if tr3.Category != CategoryNetworkRecurrence {
			t.Fatalf("trip category = %q, want %q", tr3.Category, CategoryNetworkRecurrence)
		}
		if tr3.TripID == "" {
			t.Fatal("expected non-empty TripID")
		}
		if b.State() != state.StateTripped {
			t.Fatalf("state = %s, want TRIPPED", b.State())
		}
	})

	t.Run("probe_first_then_attempt1_coalesced_then_attempt2_bypasses", func(t *testing.T) {
		b := NewNetworkBreaker(cfg)

		tr1 := b.OnFault(FaultSignal{
			Source:  ChannelProbeEdge,
			Kind:    FaultNetwork,
			Message: "probe edge fail",
			At:      t0,
		})
		if tr1.To != state.StateDegraded {
			t.Fatalf("tr1.To = %s, want DEGRADED", tr1.To)
		}

		// Attempt 1 on conv-2 arrives 2s later: coalesced, yet records conv-2 attempt 1.
		tr2 := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-2",
			AttemptNum: 1,
			Message:    "API error (attempt 1): UNAVAILABLE",
			At:         t0.Add(2 * time.Second),
		})
		if !tr2.Coalesced || tr2.To != state.StateDegraded {
			t.Fatalf("tr2 = %+v, want coalesced DEGRADED", tr2)
		}

		// Attempt 2 on conv-2 at +6s strictly increases from 1 -> bypasses coalesce window -> TRIPPED.
		tr3 := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-2",
			AttemptNum: 2,
			Message:    "API error (attempt 2): UNAVAILABLE",
			At:         t0.Add(6 * time.Second),
		})
		if tr3.Coalesced || tr3.To != state.StateTripped || tr3.Category != CategoryNetworkRecurrence {
			t.Fatalf("tr3 = %+v, want non-coalesced TRIPPED (%s)", tr3, CategoryNetworkRecurrence)
		}
	})

	t.Run("non_increasing_attempt_still_coalesces", func(t *testing.T) {
		customCfg := cfg
		customCfg.ShortWindowMaxFaults = 3
		b := NewNetworkBreaker(customCfg)

		b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-3",
			AttemptNum: 2,
			Message:    "API error (attempt 2)",
			At:         t0,
		})
		// Duplicate attempt 2 (not strictly increasing) within 10s must coalesce.
		trDup := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-3",
			AttemptNum: 2,
			Message:    "API error (attempt 2)",
			At:         t0.Add(3 * time.Second),
		})
		if !trDup.Coalesced {
			t.Fatalf("duplicate attempt 2 should coalesce, got %+v", trDup)
		}
	})
}

func TestBreakerSustainedProbeAndRules(t *testing.T) {
	cfg := config.Default("", "").NetworkBreaker
	t0 := time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)

	t.Run("short_window_120s_two_distinct_faults_trips", func(t *testing.T) {
		b := NewNetworkBreaker(cfg)
		tr1 := b.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c1", Message: "EOF", At: t0})
		if tr1.To != state.StateDegraded {
			t.Fatalf("tr1.To = %s, want DEGRADED", tr1.To)
		}
		tr2 := b.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c1", Message: "EOF", At: t0.Add(119 * time.Second)})
		if tr2.To != state.StateTripped || tr2.Category != CategoryNetworkRecurrence {
			t.Fatalf("tr2 = %+v, want TRIPPED (%s)", tr2, CategoryNetworkRecurrence)
		}
	})

	t.Run("consecutive_window_300s_three_faults_trips", func(t *testing.T) {
		b := NewNetworkBreaker(cfg)
		b.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c1", Message: "err1", At: t0})
		// 125s later: outside 120s short window -> remains DEGRADED.
		tr2 := b.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c1", Message: "err2", At: t0.Add(125 * time.Second)})
		if tr2.To != state.StateDegraded {
			t.Fatalf("tr2.To = %s, want DEGRADED", tr2.To)
		}
		// 250s later: outside 120s short window from fault 2, but 3rd consecutive fault within 300s -> TRIPPED.
		tr3 := b.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c1", Message: "err3", At: t0.Add(250 * time.Second)})
		if tr3.To != state.StateTripped || tr3.Category != CategoryNetworkConsecutive {
			t.Fatalf("tr3 = %+v, want TRIPPED (%s)", tr3, CategoryNetworkConsecutive)
		}
	})

	t.Run("success_turn_resets_consecutive_but_preserves_short_window", func(t *testing.T) {
		b := NewNetworkBreaker(cfg)
		b.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c1", Message: "err1", At: t0})
		trSucc := b.OnSuccessTurn(t0.Add(30 * time.Second))
		if trSucc.To != state.StateDegraded || trSucc.Changed {
			t.Fatalf("success at 30s should remain DEGRADED, got %+v", trSucc)
		}

		// Fault at +125s (outside 120s short window; consecutive was reset by success turn so count=1).
		tr2 := b.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c1", Message: "err2", At: t0.Add(125 * time.Second)})
		if tr2.To != state.StateDegraded {
			t.Fatalf("tr2.To = %s, want DEGRADED", tr2.To)
		}

		// Fault at +250s: consecutive count is only 2 (< 3) because success turn reset earlier fault,
		// and short window has only 1 fault -> remains DEGRADED.
		tr3 := b.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c1", Message: "err3", At: t0.Add(250 * time.Second)})
		if tr3.To != state.StateDegraded {
			t.Fatalf("tr3.To = %s, want DEGRADED after consecutive reset", tr3.To)
		}

		// Short window preservation check: success turn at +10s does NOT prevent Rule 1 within 120s.
		b2 := NewNetworkBreaker(cfg)
		b2.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c2", Message: "err1", At: t0})
		b2.OnSuccessTurn(t0.Add(10 * time.Second))
		trShort := b2.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c2", Message: "err2", At: t0.Add(60 * time.Second)})
		if trShort.To != state.StateTripped || trShort.Category != CategoryNetworkRecurrence {
			t.Fatalf("trShort = %+v, want TRIPPED (%s) because short window preserved across success turn", trShort, CategoryNetworkRecurrence)
		}
	})

	t.Run("probe_sustained_bypasses_coalesce_and_trips", func(t *testing.T) {
		b := NewNetworkBreaker(cfg)
		b.OnFault(FaultSignal{Source: ChannelProbeEdge, Kind: FaultNetwork, Message: "edge fail", At: t0})
		tr := b.OnFault(FaultSignal{Source: ChannelProbeSustained, Kind: FaultNetwork, Message: "sustained fail", At: t0.Add(5 * time.Second)})
		if tr.Coalesced || tr.To != state.StateTripped || tr.Category != CategoryNetworkRecurrence {
			t.Fatalf("sustained probe transition = %+v, want non-coalesced TRIPPED", tr)
		}
	})

	t.Run("degraded_self_heal_requires_120s_quiet_and_success_turn", func(t *testing.T) {
		// Case 1: success before 120s quiet, then Tick at 120s heals.
		b := NewNetworkBreaker(cfg)
		b.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c1", Message: "err1", At: t0})
		b.OnSuccessTurn(t0.Add(30 * time.Second))
		if tr := b.Tick(t0.Add(119 * time.Second)); tr.To != state.StateDegraded || tr.Changed {
			t.Fatalf("tick at 119s = %+v, want still DEGRADED", tr)
		}
		if tr := b.Tick(t0.Add(120 * time.Second)); tr.From != state.StateDegraded || tr.To != state.StateNormal || !tr.Changed {
			t.Fatalf("tick at 120s = %+v, want DEGRADED->NORMAL heal", tr)
		}

		// Case 2: 120s quiet without success stays DEGRADED until OnSuccessTurn arrives.
		b2 := NewNetworkBreaker(cfg)
		b2.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c1", Message: "err1", At: t0})
		if tr := b2.Tick(t0.Add(180 * time.Second)); tr.To != state.StateDegraded || tr.Changed {
			t.Fatalf("tick without success = %+v, want DEGRADED", tr)
		}
		if tr := b2.OnSuccessTurn(t0.Add(185 * time.Second)); tr.From != state.StateDegraded || tr.To != state.StateNormal || !tr.Changed {
			t.Fatalf("success after 185s quiet = %+v, want DEGRADED->NORMAL heal", tr)
		}
	})

	t.Run("fatal_auth_and_quota_zero_tolerance", func(t *testing.T) {
		bAuth := NewNetworkBreaker(cfg)
		trAuth := bAuth.OnFault(FaultSignal{
			Source:  ChannelTranscript,
			Kind:    FaultFatalAuth,
			ConvID:  "c-auth",
			Message: "UNAUTHENTICATED (code 401)",
			At:      t0,
		})
		if trAuth.From != state.StateNormal || trAuth.To != state.StateTripped || !trAuth.Changed || trAuth.Category != CategoryFatalAuth {
			t.Fatalf("fatal auth = %+v, want immediate NORMAL->TRIPPED (%s)", trAuth, CategoryFatalAuth)
		}

		bQuota := NewNetworkBreaker(cfg)
		// Even 1s after a network fault (inside coalesce window), FATAL_QUOTA must trip immediately.
		bQuota.OnFault(FaultSignal{Source: ChannelProbeEdge, Kind: FaultNetwork, Message: "edge", At: t0})
		trQuota := bQuota.OnFault(FaultSignal{
			Source:  ChannelTranscript,
			Kind:    FaultFatalQuota,
			ConvID:  "c-quota",
			Message: "RESOURCE_EXHAUSTED (code 429)",
			At:      t0.Add(time.Second),
		})
		if trQuota.To != state.StateTripped || trQuota.Category != CategoryFatalQuota {
			t.Fatalf("fatal quota = %+v, want immediate TRIPPED (%s)", trQuota, CategoryFatalQuota)
		}
	})

	t.Run("tripped_latch_never_auto_unlocks_until_explicit_unlock", func(t *testing.T) {
		b := NewNetworkBreaker(cfg)
		b.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultFatalAuth, ConvID: "c1", Message: "401", At: t0})

		for i := 1; i <= 5; i++ {
			trSucc := b.OnSuccessTurn(t0.Add(time.Duration(i) * time.Minute))
			if trSucc.To != state.StateTripped || trSucc.Changed || b.State() != state.StateTripped {
				t.Fatalf("OnSuccessTurn #%d unexpectedly changed TRIPPED state: %+v", i, trSucc)
			}
			trTick := b.Tick(t0.Add(time.Duration(i) * time.Hour))
			if trTick.To != state.StateTripped || trTick.Changed || b.State() != state.StateTripped {
				t.Fatalf("Tick #%d unexpectedly changed TRIPPED state: %+v", i, trTick)
			}
		}

		b.Unlock(t0.Add(6 * time.Hour))
		if b.State() != state.StateNormal {
			t.Fatalf("state after Unlock = %s, want NORMAL", b.State())
		}

		// After unlock, windows are clean so a single network fault goes to DEGRADED (not TRIPPED).
		trNext := b.OnFault(FaultSignal{Source: ChannelTranscript, Kind: FaultNetwork, ConvID: "c1", Message: "err", At: t0.Add(6*time.Hour + time.Second)})
		if trNext.From != state.StateNormal || trNext.To != state.StateDegraded {
			t.Fatalf("post-unlock fault = %+v, want NORMAL->DEGRADED", trNext)
		}
	})

	t.Run("force_trip_and_restore_persisted_state", func(t *testing.T) {
		b := NewNetworkBreaker(cfg)
		b.ForceTrip(CategoryManualEmergency, "manual emergency stop", t0)
		if b.State() != state.StateTripped {
			t.Fatalf("state after ForceTrip = %s, want TRIPPED", b.State())
		}
		snap := b.Snapshot()
		if snap.TripCategory != CategoryManualEmergency || snap.TripReason != "manual emergency stop" || snap.TripID == "" {
			t.Fatalf("unexpected snapshot after ForceTrip: %+v", snap)
		}

		// Restore persisted TRIPPED state into a brand-new breaker instance.
		persisted := state.Default()
		persisted.GlobalState = state.StateTripped
		persisted.TripID = snap.TripID
		persisted.TripCategory = snap.TripCategory
		persisted.TripReason = snap.TripReason
		persisted.TrippedAt = t0.Format(time.RFC3339)

		restored := NewNetworkBreaker(cfg)
		restored.RestoreState(persisted)
		if restored.State() != state.StateTripped {
			t.Fatalf("restored state = %s, want TRIPPED", restored.State())
		}
		if tr := restored.OnSuccessTurn(t0.Add(10 * time.Minute)); tr.To != state.StateTripped {
			t.Fatalf("restored TRIPPED unlocked on success: %+v", tr)
		}
		restored.Unlock(t0.Add(11 * time.Minute))
		if restored.State() != state.StateNormal {
			t.Fatalf("restored state after Unlock = %s, want NORMAL", restored.State())
		}
	})
}

func TestBreakerMultiConvSuccessAndOutOfOrderTimestamps(t *testing.T) {
	cfg := config.Default("", "").NetworkBreaker
	t0 := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)

	t.Run("concurrent_conv_success_does_not_clear_other_conv_attempt_bypass", func(t *testing.T) {
		b := NewNetworkBreaker(cfg)

		tr1 := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-a",
			AttemptNum: 1,
			Message:    "API error (attempt 1): UNAVAILABLE",
			At:         t0,
		})
		if tr1.To != state.StateDegraded {
			t.Fatalf("conv-a attempt 1 = %+v, want DEGRADED", tr1)
		}

		// Concurrent conv-b succeeds 3s later; must NOT wipe conv-a's attempt watermark.
		trSucc := b.OnSuccessTurn(t0.Add(3 * time.Second))
		if trSucc.To != state.StateDegraded {
			t.Fatalf("conv-b success at +3s = %+v, want DEGRADED", trSucc)
		}

		// conv-a attempt 2 at +6s (inside 10s coalesce window) must still bypass and trip.
		tr2 := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-a",
			AttemptNum: 2,
			Message:    "API error (attempt 2): UNAVAILABLE",
			At:         t0.Add(6 * time.Second),
		})
		if tr2.Coalesced || tr2.To != state.StateTripped || tr2.Category != CategoryNetworkRecurrence {
			t.Fatalf("conv-a attempt 2 after conv-b success = %+v, want non-coalesced TRIPPED (%s)", tr2, CategoryNetworkRecurrence)
		}
	})

	t.Run("out_of_order_attempt1_inside_coalesce_does_not_lower_higher_attempt", func(t *testing.T) {
		customCfg := cfg
		customCfg.ShortWindowMaxFaults = 3
		b := NewNetworkBreaker(customCfg)

		b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-ooo",
			AttemptNum: 2,
			Message:    "API error (attempt 2)",
			At:         t0.Add(6 * time.Second),
		})
		// Delayed attempt 1 arrives with older timestamp (t0) inside coalesce window: must coalesce and NOT reset watermark to 1.
		trLate1 := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-ooo",
			AttemptNum: 1,
			Message:    "API error (attempt 1)",
			At:         t0,
		})
		if !trLate1.Coalesced {
			t.Fatalf("delayed attempt 1 = %+v, want coalesced", trLate1)
		}
		// Duplicate attempt 2 at t0+7s must still coalesce (not treated as 2 > 1).
		trDup2 := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-ooo",
			AttemptNum: 2,
			Message:    "API error (attempt 2)",
			At:         t0.Add(7 * time.Second),
		})
		if !trDup2.Coalesced {
			t.Fatalf("duplicate attempt 2 after delayed attempt 1 = %+v, want coalesced", trDup2)
		}
	})

	t.Run("out_of_order_cross_channel_inside_coalesce_preserves_timestamps_and_entries", func(t *testing.T) {
		b := NewNetworkBreaker(cfg)

		// Channel 3 probe fires at t0+2s first.
		trProbe := b.OnFault(FaultSignal{
			Source:  ChannelProbeEdge,
			Kind:    FaultNetwork,
			Message: "probe edge fail",
			At:      t0.Add(2 * time.Second),
		})
		if trProbe.To != state.StateDegraded {
			t.Fatalf("probe fault = %+v, want DEGRADED", trProbe)
		}

		// Delayed Channel 2 transcript fault with older CreatedAt=t0 (-2s delta) must coalesce symmetrically.
		trTx := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-delay",
			AttemptNum: 1,
			Message:    "API error (attempt 1): UNAVAILABLE",
			At:         t0,
		})
		if !trTx.Coalesced || trTx.To != state.StateDegraded {
			t.Fatalf("delayed transcript fault = %+v, want coalesced DEGRADED", trTx)
		}

		snap := b.Snapshot()
		if len(snap.RecentFaults) != 1 || snap.RecentFaults[0].Source != string(ChannelProbeEdge) {
			t.Fatalf("expected newer probe fault preserved, got %+v", snap.RecentFaults)
		}
		// Monotonic lastFaultAt must remain t0+2s, so heal does NOT happen at t0+121s (only 119s after t0+2s).
		b.OnSuccessTurn(t0.Add(30 * time.Second))
		if trEarly := b.Tick(t0.Add(121 * time.Second)); trEarly.To != state.StateDegraded {
			t.Fatalf("tick at t0+121s should still be DEGRADED (119s since probe at t0+2s), got %+v", trEarly)
		}
		if trHeal := b.Tick(t0.Add(122 * time.Second)); trHeal.To != state.StateNormal || !trHeal.Changed {
			t.Fatalf("tick at t0+122s should heal DEGRADED->NORMAL, got %+v", trHeal)
		}
	})

	t.Run("out_of_order_outside_coalesce_preserves_newer_fault_entries", func(t *testing.T) {
		customCfg := cfg
		customCfg.ShortWindowMaxFaults = 3
		b := NewNetworkBreaker(customCfg)

		// Newer probe arrives at t0+20s.
		b.OnFault(FaultSignal{
			Source:  ChannelProbeEdge,
			Kind:    FaultNetwork,
			Message: "probe edge at +20s",
			At:      t0.Add(20 * time.Second),
		})
		// Delayed transcript arrives with CreatedAt=t0 (20s older -> outside 10s coalesce window).
		trDelayed := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-ooo-wide",
			AttemptNum: 1,
			Message:    "delayed fault at t0",
			At:         t0,
		})
		if trDelayed.Coalesced || trDelayed.To != state.StateDegraded {
			t.Fatalf("out-of-order outside coalesce = %+v, want non-coalesced DEGRADED", trDelayed)
		}

		snap := b.Snapshot()
		if len(snap.RecentFaults) != 2 {
			t.Fatalf("expected both newer (+20s) and delayed (t0) faults preserved, got %d: %+v", len(snap.RecentFaults), snap.RecentFaults)
		}
		// Third fault at t0+40s must see all 3 faults in short window and trip (proving newer +20s entry was not wiped).
		tr3 := b.OnFault(FaultSignal{
			Source:  ChannelProcNet,
			Kind:    FaultNetwork,
			Message: "procnet stall at +40s",
			At:      t0.Add(40 * time.Second),
		})
		if tr3.To != state.StateTripped || tr3.Category != CategoryNetworkRecurrence {
			t.Fatalf("third fault with preserved window = %+v, want TRIPPED (%s)", tr3, CategoryNetworkRecurrence)
		}
	})

	t.Run("out_of_order_expired_fault_does_not_false_trip_windows", func(t *testing.T) {
		// Subcase A: newer fault at t0+200s (DEGRADED), delayed fault at t0 (>120s ShortWindowSec).
		b := NewNetworkBreaker(cfg)
		b.OnFault(FaultSignal{
			Source:  ChannelProbeEdge,
			Kind:    FaultNetwork,
			Message: "probe edge at +200s",
			At:      t0.Add(200 * time.Second),
		})
		trDelayed200 := b.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-expired-short",
			AttemptNum: 1,
			Message:    "delayed fault 200s older",
			At:         t0,
		})
		if trDelayed200.To != state.StateDegraded || trDelayed200.Changed || b.State() != state.StateDegraded {
			t.Fatalf("200s-old delayed fault must not false-trip short window, got %+v", trDelayed200)
		}

		// Subcase B: newer fault at t0+400s (DEGRADED), delayed fault at t0 (>300s ConsecutiveWindowSec & >120s ShortWindowSec).
		b2 := NewNetworkBreaker(cfg)
		b2.OnFault(FaultSignal{
			Source:  ChannelProbeEdge,
			Kind:    FaultNetwork,
			Message: "probe edge at +400s",
			At:      t0.Add(400 * time.Second),
		})
		trDelayed400 := b2.OnFault(FaultSignal{
			Source:     ChannelTranscript,
			Kind:       FaultNetwork,
			ConvID:     "conv-expired-consec",
			AttemptNum: 1,
			Message:    "delayed fault 400s older",
			At:         t0,
		})
		if trDelayed400.To != state.StateDegraded || b2.State() != state.StateDegraded {
			t.Fatalf("400s-old delayed fault must remain DEGRADED, got %+v", trDelayed400)
		}
		if snap := b2.Snapshot(); len(snap.RecentFaults) != 1 {
			t.Fatalf("expired 400s-old fault must not append to RecentFaults, got %+v", snap.RecentFaults)
		}
		// One more fault at t0+550s (150s after +400s): total consecutive in window is 2 (<3) -> still DEGRADED.
		trNext := b2.OnFault(FaultSignal{
			Source:  ChannelProcNet,
			Kind:    FaultNetwork,
			Message: "stall at +550s",
			At:      t0.Add(550 * time.Second),
		})
		if trNext.To != state.StateDegraded || b2.State() != state.StateDegraded {
			t.Fatalf("fault at +550s should have only 2 consecutive faults in window (stay DEGRADED), got %+v", trNext)
		}
	})
}
