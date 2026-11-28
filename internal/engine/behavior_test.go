package engine

import (
	"testing"
	"time"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
)

func TestBehaviorRepeatToolAndActiveClock(t *testing.T) {
	cfg := config.Default("", "").BehaviorGuard
	t0 := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)

	t.Run("canonical_hash_ignores_key_order_and_nested_maps", func(t *testing.T) {
		args1 := map[string]any{
			"path":    "foo.go",
			"options": map[string]any{"b": 2, "a": 1},
			"items": []any{
				map[string]any{"z": true, "y": "ok"},
			},
		}
		args2 := map[string]any{
			"items": []any{
				map[string]any{"y": "ok", "z": true},
			},
			"options": map[string]any{"a": 1, "b": 2},
			"path":    "foo.go",
		}
		h1 := CanonicalToolHash("read_file", args1)
		h2 := CanonicalToolHash("read_file", args2)
		if h1 == "" || h1 != h2 {
			t.Fatalf("canonical hashes differ: %q vs %q", h1, h2)
		}
		if CanonicalToolHash("read_file", nil) != CanonicalToolHash("read_file", map[string]any{}) {
			t.Fatal("nil args and empty map args must produce identical canonical hash")
		}
	})

	t.Run("repeat_tool_warn_60s_and_force_ask_120s_windows", func(t *testing.T) {
		g := NewBehaviorGuard(cfg)
		argsA := map[string]any{"path": "a.go", "StartLine": 1, "EndLine": 50}
		argsB := map[string]any{"EndLine": 50, "path": "a.go", "StartLine": 1}

		if d := g.OnToolUse("conv-1", "read_file", argsA, t0); d.Action != BehaviorNone {
			t.Fatalf("call 1 = %+v, want NONE", d)
		}
		if d := g.OnToolUse("conv-1", "read_file", argsB, t0.Add(15*time.Second)); d.Action != BehaviorNone {
			t.Fatalf("call 2 = %+v, want NONE", d)
		}
		if d := g.OnToolUse("conv-1", "read_file", argsA, t0.Add(30*time.Second)); d.Action != BehaviorWarn || d.Metric != "repeat_tool" {
			t.Fatalf("call 3 = %+v, want WARN (repeat_tool)", d)
		}
		if d := g.OnToolUse("conv-1", "read_file", argsB, t0.Add(45*time.Second)); d.Action != BehaviorWarn {
			t.Fatalf("call 4 = %+v, want WARN", d)
		}
		if d := g.OnToolUse("conv-1", "read_file", argsA, t0.Add(90*time.Second)); d.Action != BehaviorForceAsk || d.Metric != "repeat_tool" {
			t.Fatalf("call 5 = %+v, want FORCE_ASK (repeat_tool)", d)
		}

		// After 120s slides past all earlier calls, count resets cleanly.
		if d := g.OnToolUse("conv-1", "read_file", argsA, t0.Add(220*time.Second)); d.Action != BehaviorNone {
			t.Fatalf("call after 120s window expiry = %+v, want NONE", d)
		}

		// Calls spaced 50s apart: 3rd at 100s has only 2 within 60s -> no warn; 4th at 150s has 3 within 120s -> no ask.
		g2 := NewBehaviorGuard(cfg)
		for i, offset := range []time.Duration{0, 50 * time.Second, 100 * time.Second, 150 * time.Second} {
			d := g2.OnToolUse("conv-spacing", "read_file", argsA, t0.Add(offset))
			if d.Action != BehaviorNone {
				t.Fatalf("spaced call #%d at +%s got %+v, want NONE", i+1, offset, d)
			}
		}
	})

	t.Run("idle_wait_between_stop_and_start_excluded_from_active_clock", func(t *testing.T) {
		g := NewBehaviorGuard(cfg)

		// Turn 1: 9m active, followed by 60m idle wait.
		if d := g.OnInvocationStart("conv-clock", t0); d.Action != BehaviorNone {
			t.Fatalf("turn 1 start = %+v", d)
		}
		g.OnInvocationStop("conv-clock", t0.Add(9*time.Minute))
		if decs := g.Tick(t0.Add(69 * time.Minute)); len(decs) != 0 {
			t.Fatalf("60m idle wait triggered tick decisions: %+v", decs)
		}
		if got := g.ActiveDuration("conv-clock", t0.Add(69*time.Minute)); got != 9*time.Minute {
			t.Fatalf("active duration after 60m idle = %s, want 9m", got)
		}

		// Turn 2: 9m active (total 18m), followed by another 60m idle wait.
		t2 := t0.Add(69 * time.Minute)
		if d := g.OnInvocationStart("conv-clock", t2); d.Action != BehaviorNone {
			t.Fatalf("turn 2 start = %+v", d)
		}
		g.OnInvocationStop("conv-clock", t2.Add(9*time.Minute))
		if decs := g.Tick(t2.Add(69 * time.Minute)); len(decs) != 0 {
			t.Fatalf("second 60m idle wait triggered tick decisions: %+v", decs)
		}
		if got := g.ActiveDuration("conv-clock", t2.Add(69*time.Minute)); got != 18*time.Minute {
			t.Fatalf("active duration after turn 2 = %s, want 18m", got)
		}

		// Turn 3: 8m active (total 26m > 25m no-progress pause threshold).
		t3 := t2.Add(69 * time.Minute)
		if d := g.OnInvocationStart("conv-clock", t3); d.Action != BehaviorNone {
			t.Fatalf("turn 3 start = %+v", d)
		}
		g.OnInvocationStop("conv-clock", t3.Add(8*time.Minute))
		decs := g.Tick(t3.Add(8 * time.Minute))
		d, ok := decs["conv-clock"]
		if !ok || d.Action != BehaviorPause || d.Metric != "no_progress" {
			t.Fatalf("tick at 26m active no progress = %+v, want PAUSE (no_progress)", decs)
		}

		// Subsequent PreInvocation while paused immediately returns PAUSE.
		if dNext := g.OnInvocationStart("conv-clock", t3.Add(9*time.Minute)); dNext.Action != BehaviorPause {
			t.Fatalf("start while paused = %+v, want PAUSE", dNext)
		}
	})

	t.Run("active_budget_45m_warns_at_80pct_and_pauses_at_100pct", func(t *testing.T) {
		g := NewBehaviorGuard(cfg)
		cur := t0
		// Run 4 turns of 9m each (36m = 80% of 45m), recording edit_file progress each turn so no_progress never fires.
		for i := 0; i < 4; i++ {
			d := g.OnInvocationStart("conv-45m", cur)
			if d.Action != BehaviorNone {
				t.Fatalf("turn %d start = %+v, want NONE", i+1, d)
			}
			g.OnToolUse("conv-45m", "edit_file", map[string]any{"file": "a.go", "step": i}, cur.Add(time.Minute))
			g.OnInvocationStop("conv-45m", cur.Add(9*time.Minute))
			cur = cur.Add(30 * time.Minute) // include idle time between turns
		}

		decs36 := g.Tick(cur)
		if decs36["conv-45m"].Action != BehaviorWarn || decs36["conv-45m"].Metric != "active_time" {
			t.Fatalf("at 36m (80%% of 45m) tick = %+v, want WARN (active_time)", decs36)
		}

		// Turn 5: 9m more -> 45m total (100%).
		g.OnInvocationStart("conv-45m", cur)
		g.OnToolUse("conv-45m", "edit_file", map[string]any{"file": "a.go", "step": 5}, cur.Add(time.Minute))
		g.OnInvocationStop("conv-45m", cur.Add(9*time.Minute))
		decs45 := g.Tick(cur.Add(9 * time.Minute))
		if decs45["conv-45m"].Action != BehaviorPause || decs45["conv-45m"].Metric != "active_time" {
			t.Fatalf("at 45m (100%% of 45m) tick = %+v, want PAUSE (active_time)", decs45)
		}
	})

	t.Run("active_clock_capped_at_lease_ttl_600s", func(t *testing.T) {
		g := NewBehaviorGuard(cfg)
		g.OnInvocationStart("conv-ttl", t0)
		// Missing Stop for 30m: active clock must be capped at DefaultLeaseTTL (600s = 10m).
		decs := g.Tick(t0.Add(30 * time.Minute))
		if len(decs) != 0 {
			t.Fatalf("single missing Stop should cap at 600s TTL without triggering 25m pause, got %+v", decs)
		}
		if got := g.ActiveDuration("conv-ttl", t0.Add(30*time.Minute)); got != DefaultLeaseTTL {
			t.Fatalf("active duration after 30m orphan = %s, want %s", got, DefaultLeaseTTL)
		}
		// Late Stop after TTL reclamation must not double-count.
		g.OnInvocationStop("conv-ttl", t0.Add(35*time.Minute))
		if got := g.ActiveDuration("conv-ttl", t0.Add(35*time.Minute)); got != DefaultLeaseTTL {
			t.Fatalf("active duration after late Stop = %s, want %s", got, DefaultLeaseTTL)
		}
	})
}

func TestBehaviorDualTokenBudgetsAndExtend(t *testing.T) {
	cfg := config.Default("", "").BehaviorGuard
	t0 := time.Date(2026, 11, 24, 11, 0, 0, 0, time.UTC)

	t.Run("total_tokens_50M_warn_pause_extend_and_reload", func(t *testing.T) {
		g := NewBehaviorGuard(cfg)
		if d := g.OnTokens("conv-tok", 39_000_000, 500_000, t0); d.Action != BehaviorNone {
			t.Fatalf("39M tokens = %+v, want NONE", d)
		}
		if d := g.OnTokens("conv-tok", 1_000_000, 100_000, t0.Add(time.Minute)); d.Action != BehaviorWarn || d.Metric != "total_tokens" {
			t.Fatalf("40M tokens (80%%) = %+v, want WARN (total_tokens)", d)
		}
		if d := g.OnTokens("conv-tok", 10_000_000, 100_000, t0.Add(2*time.Minute)); d.Action != BehaviorPause || d.Metric != "total_tokens" {
			t.Fatalf("50M tokens (100%%) = %+v, want PAUSE (total_tokens)", d)
		}
		if d := g.OnInvocationStart("conv-tok", t0.Add(3*time.Minute)); d.Action != BehaviorPause {
			t.Fatalf("OnInvocationStart while paused = %+v, want PAUSE", d)
		}

		// Also advance no-progress clock to verify ResumeConversation resets no_progress timer.
		ov := g.ResumeConversation("conv-tok", true, t0.Add(4*time.Minute))
		if ov.ExtraTotalTokens != 25_000_000 || ov.ExtraUncachedTokens != 2_500_000 || ov.ExtraInvocations != 40 || ov.ExtraActiveMin != 22.5 {
			t.Fatalf("unexpected override after +50%% extend: %+v", ov)
		}
		if ov.NoProgressResetAt == "" {
			t.Fatal("expected NoProgressResetAt to be populated")
		}

		// Total limit is now 75M (50M used = 66.7% < 80%) -> allowed!
		if d := g.OnInvocationStart("conv-tok", t0.Add(5*time.Minute)); d.Action != BehaviorNone {
			t.Fatalf("start after resume = %+v, want NONE", d)
		}
		// Add 10M -> 60M (80% of 75M) -> WARN.
		if d := g.OnTokens("conv-tok", 10_000_000, 0, t0.Add(6*time.Minute)); d.Action != BehaviorWarn || d.Metric != "total_tokens" {
			t.Fatalf("60M / 75M = %+v, want WARN", d)
		}
		// Add 15M -> 75M (100% of 75M) -> PAUSE.
		if d := g.OnTokens("conv-tok", 15_000_000, 0, t0.Add(7*time.Minute)); d.Action != BehaviorPause || d.Metric != "total_tokens" {
			t.Fatalf("75M / 75M = %+v, want PAUSE", d)
		}

		// Persisted overrides loaded into a fresh BehaviorGuard after restart must preserve 75M limit.
		restarted := NewBehaviorGuard(cfg)
		restarted.LoadOverrides(map[string]state.ConversationOverride{"conv-tok": ov})
		if d := restarted.OnTokens("conv-tok", 55_000_000, 100_000, t0.Add(10*time.Minute)); d.Action != BehaviorNone {
			t.Fatalf("55M / 75M after LoadOverrides = %+v, want NONE", d)
		}
		if d := restarted.OnTokens("conv-tok", 20_000_000, 100_000, t0.Add(11*time.Minute)); d.Action != BehaviorPause {
			t.Fatalf("75M / 75M after LoadOverrides = %+v, want PAUSE", d)
		}
	})

	t.Run("uncached_tokens_5M_warn_pause_and_extend", func(t *testing.T) {
		g := NewBehaviorGuard(cfg)
		if d := g.OnTokens("conv-uncached", 4_000_000, 4_000_000, t0); d.Action != BehaviorWarn || d.Metric != "uncached_tokens" {
			t.Fatalf("4M uncached (80%%) = %+v, want WARN (uncached_tokens)", d)
		}
		if d := g.OnTokens("conv-uncached", 1_000_000, 1_000_000, t0.Add(time.Minute)); d.Action != BehaviorPause || d.Metric != "uncached_tokens" {
			t.Fatalf("5M uncached (100%%) = %+v, want PAUSE (uncached_tokens)", d)
		}
		g.ResumeConversation("conv-uncached", true, t0.Add(2*time.Minute))
		// Extended uncached limit is 7.5M: 5M + 1M = 6M (80% of 7.5M) -> WARN, +1.5M = 7.5M -> PAUSE.
		if d := g.OnTokens("conv-uncached", 1_000_000, 1_000_000, t0.Add(3*time.Minute)); d.Action != BehaviorWarn || d.Metric != "uncached_tokens" {
			t.Fatalf("6M / 7.5M uncached = %+v, want WARN", d)
		}
		if d := g.OnTokens("conv-uncached", 1_500_000, 1_500_000, t0.Add(4*time.Minute)); d.Action != BehaviorPause || d.Metric != "uncached_tokens" {
			t.Fatalf("7.5M / 7.5M uncached = %+v, want PAUSE", d)
		}
	})
}

func TestBehaviorProgressToolsInvocationsAndZeroDisabling(t *testing.T) {
	cfg := config.Default("", "").BehaviorGuard
	t0 := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

	t.Run("progress_tools_and_run_command_fingerprint", func(t *testing.T) {
		g := NewBehaviorGuard(cfg)
		cur := t0
		// Turn 1: 5m active with read_file (NOT substantive progress).
		g.OnInvocationStart("conv-prog", cur)
		g.OnToolUse("conv-prog", "read_file", map[string]any{"path": "x.go"}, cur.Add(time.Minute))
		g.OnInvocationStop("conv-prog", cur.Add(5*time.Minute))
		cur = cur.Add(10 * time.Minute)

		// Turn 2: run_command A (distinct fingerprint -> resets no_progress from 5m back to 0 at 6m), then fails.
		g.OnInvocationStart("conv-prog", cur)
		g.OnToolUse("conv-prog", "run_command", map[string]any{"CommandLine": "go test ./..."}, cur.Add(time.Minute))
		g.OnToolFailure("conv-prog", cur.Add(2*time.Minute))
		g.OnInvocationStop("conv-prog", cur.Add(5*time.Minute))
		cur = cur.Add(10 * time.Minute)

		// Turn 3: distinct run_command B (different fingerprint -> resets no_progress again at 11m!).
		g.OnInvocationStart("conv-prog", cur)
		g.OnToolUse("conv-prog", "run_command", map[string]any{"CommandLine": "go vet ./..."}, cur.Add(time.Minute))
		g.OnInvocationStop("conv-prog", cur.Add(5*time.Minute))
		cur = cur.Add(10 * time.Minute)

		// Turns 4..6 (9m + 9m + 8m = 26m active since turn 3's command): repeating SAME failed command A must NOT reset no_progress!
		// Total active is 5+5+5+9+9+8 = 41m (< 45m active_time limit), but active since progress is 4+26 = 30m (> 25m no_progress limit).
		for _, dur := range []time.Duration{9 * time.Minute, 9 * time.Minute, 8 * time.Minute} {
			g.OnInvocationStart("conv-prog", cur)
			g.OnToolUse("conv-prog", "run_command", map[string]any{"CommandLine": "go test ./..."}, cur.Add(time.Minute))
			g.OnToolFailure("conv-prog", cur.Add(2*time.Minute))
			g.OnInvocationStop("conv-prog", cur.Add(dur))
			cur = cur.Add(15 * time.Minute)
		}
		decs := g.Tick(cur)
		if decs["conv-prog"].Action != BehaviorPause || decs["conv-prog"].Metric != "no_progress" {
			t.Fatalf("same failed command should not reset no_progress, got %+v", decs)
		}

		// Verify write_file and edit_file reset no_progress and allow retrying command afterward.
		g2 := NewBehaviorGuard(cfg)
		cur2 := t0
		for i := 0; i < 2; i++ {
			g2.OnInvocationStart("conv-edit", cur2)
			g2.OnInvocationStop("conv-edit", cur2.Add(9*time.Minute))
			cur2 = cur2.Add(15 * time.Minute)
		}
		// At 18m active: edit_file resets no_progress to 0.
		g2.OnInvocationStart("conv-edit", cur2)
		g2.OnToolUse("conv-edit", "edit_file", map[string]any{"path": "main.go"}, cur2.Add(time.Minute))
		g2.OnInvocationStop("conv-edit", cur2.Add(9*time.Minute))
		cur2 = cur2.Add(15 * time.Minute)
		// Another 9m with write_file: total active = 36m, since last progress <= 9m -> no no_progress pause!
		g2.OnInvocationStart("conv-edit", cur2)
		g2.OnToolUse("conv-edit", "write_file", map[string]any{"path": "new.go"}, cur2.Add(time.Minute))
		g2.OnInvocationStop("conv-edit", cur2.Add(9*time.Minute))
		decs2 := g2.Tick(cur2.Add(9 * time.Minute))
		if decs2["conv-edit"].Action == BehaviorPause {
			t.Fatalf("edit_file/write_file should have reset no_progress, got %+v", decs2)
		}
	})

	t.Run("invocation_budget_and_no_progress_warn_thresholds", func(t *testing.T) {
		g := NewBehaviorGuard(cfg)
		for i := 1; i <= 63; i++ {
			d := g.OnInvocationStart("conv-inv", t0.Add(time.Duration(i)*time.Second))
			if d.Action != BehaviorNone {
				t.Fatalf("invocation %d = %+v, want NONE", i, d)
			}
			g.OnInvocationStop("conv-inv", t0.Add(time.Duration(i)*time.Second+500*time.Millisecond))
		}
		// 64 = 80% of 80 -> WARN.
		if d := g.OnInvocationStart("conv-inv", t0.Add(64*time.Second)); d.Action != BehaviorWarn || d.Metric != "invocations" {
			t.Fatalf("invocation 64 = %+v, want WARN (invocations)", d)
		}
		g.OnInvocationStop("conv-inv", t0.Add(64*time.Second+500*time.Millisecond))
		for i := 65; i <= 79; i++ {
			g.OnInvocationStart("conv-inv", t0.Add(time.Duration(i)*time.Second))
			g.OnInvocationStop("conv-inv", t0.Add(time.Duration(i)*time.Second+500*time.Millisecond))
		}
		// 80 = 100% of 80 -> PAUSE.
		if d := g.OnInvocationStart("conv-inv", t0.Add(80*time.Second)); d.Action != BehaviorPause || d.Metric != "invocations" {
			t.Fatalf("invocation 80 = %+v, want PAUSE (invocations)", d)
		}

		// No-progress warn requires > 15m active AND > 20 invocations.
		gNP := NewBehaviorGuard(cfg)
		cur := t0
		for i := 1; i <= 21; i++ {
			gNP.OnInvocationStart("conv-npw", cur)
			gNP.OnInvocationStop("conv-npw", cur.Add(time.Minute))
			cur = cur.Add(2 * time.Minute)
		}
		// 21m active (> 15m) and 21 invocations (> 20) -> WARN once.
		decs := gNP.Tick(cur)
		if decs["conv-npw"].Action != BehaviorWarn || decs["conv-npw"].Metric != "no_progress" {
			t.Fatalf("no_progress warn at 21m/21 inv = %+v, want WARN (no_progress)", decs)
		}
		if decsDup := gNP.Tick(cur.Add(time.Minute)); len(decsDup) != 0 {
			t.Fatalf("subsequent Tick must not repeat no_progress warn, got %+v", decsDup)
		}
	})

	t.Run("zero_budgets_and_disabled_guard_disable_checks", func(t *testing.T) {
		zeroCfg := config.BehaviorGuardConfig{
			Enabled:                 true,
			RepeatToolWarnCount:     0,
			RepeatToolWarnWindowSec: 60,
			RepeatToolAskCount:      0,
			RepeatToolAskWindowSec:  120,
			NoProgressWarnMin:       0,
			NoProgressPauseMin:      0,
			BudgetMaxActiveMin:      0,
			BudgetMaxInvocations:    0,
			BudgetMaxTotalTokens:    0,
			BudgetMaxUncachedTokens: 0,
			BudgetExtendRatio:       0.5,
		}
		g := NewBehaviorGuard(zeroCfg)
		cur := t0
		for i := 0; i < 100; i++ {
			if d := g.OnInvocationStart("conv-zero", cur); d.Action != BehaviorNone {
				t.Fatalf("zero config start %d = %+v, want NONE", i, d)
			}
			if d := g.OnToolUse("conv-zero", "read_file", map[string]any{"p": "same"}, cur); d.Action != BehaviorNone {
				t.Fatalf("zero config tool %d = %+v, want NONE", i, d)
			}
			if d := g.OnTokens("conv-zero", 10_000_000, 5_000_000, cur); d.Action != BehaviorNone {
				t.Fatalf("zero config tokens %d = %+v, want NONE", i, d)
			}
			g.OnInvocationStop("conv-zero", cur.Add(time.Minute))
			cur = cur.Add(2 * time.Minute)
		}
		if decs := g.Tick(cur); len(decs) != 0 {
			t.Fatalf("zero config tick = %+v, want empty", decs)
		}

		disabledCfg := cfg
		disabledCfg.Enabled = false
		gDis := NewBehaviorGuard(disabledCfg)
		if d := gDis.OnTokens("conv-dis", 999_999_999, 999_999_999, t0); d.Action != BehaviorNone {
			t.Fatalf("disabled guard tokens = %+v, want NONE", d)
		}
	})
}

func TestBehaviorWarnDedupAndIndependentTokenMetrics(t *testing.T) {
	cfg := config.Default("", "").BehaviorGuard
	t0 := time.Date(2026, 11, 28, 14, 0, 0, 0, time.UTC)

	t.Run("invocations_80pct_warns_once_until_resume", func(t *testing.T) {
		g := NewBehaviorGuard(cfg)
		warnCount := 0
		for i := 1; i <= 79; i++ {
			ts := t0.Add(time.Duration(i) * time.Second)
			d := g.OnInvocationStart("conv-inv-dedup", ts)
			if d.Action == BehaviorWarn {
				warnCount++
				if i != 64 || d.Metric != "invocations" {
					t.Fatalf("unexpected warn at invocation %d: %+v", i, d)
				}
			} else if d.Action != BehaviorNone {
				t.Fatalf("unexpected action at invocation %d: %+v", i, d)
			}
			// Tick right after 80% must not re-emit the same invocations warning.
			if decs := g.Tick(ts.Add(100 * time.Millisecond)); len(decs) != 0 {
				t.Fatalf("Tick after invocation %d unexpectedly emitted %+v", i, decs)
			}
			g.OnInvocationStop("conv-inv-dedup", ts.Add(200*time.Millisecond))
		}
		if warnCount != 1 {
			t.Fatalf("expected exactly 1 invocations 80%% warning across turns 1..79, got %d", warnCount)
		}

		// Pause at 80, resume with +50% (limit 120), then verify 96 warns once and 97..119 do not spam.
		if d := g.OnInvocationStart("conv-inv-dedup", t0.Add(80*time.Second)); d.Action != BehaviorPause {
			t.Fatalf("invocation 80 = %+v, want PAUSE", d)
		}
		g.ResumeConversation("conv-inv-dedup", true, t0.Add(81*time.Second))
		warnAfterResume := 0
		for i := 81; i <= 119; i++ {
			ts := t0.Add(time.Duration(i+1) * time.Second)
			d := g.OnInvocationStart("conv-inv-dedup", ts)
			if d.Action == BehaviorWarn {
				warnAfterResume++
				if i != 96 || d.Metric != "invocations" {
					t.Fatalf("unexpected post-resume warn at %d: %+v", i, d)
				}
			}
			g.OnInvocationStop("conv-inv-dedup", ts.Add(200*time.Millisecond))
		}
		if warnAfterResume != 1 {
			t.Fatalf("expected 1 post-resume invocations warning, got %d", warnAfterResume)
		}
	})

	t.Run("tokens_80pct_dedup_and_uncached_not_shadowed_by_total", func(t *testing.T) {
		g := NewBehaviorGuard(cfg)

		// Cross 80% total_tokens (40M / 50M) while uncached is only 1M / 5M -> warn total_tokens once.
		if d := g.OnTokens("conv-tok-indep", 40_000_000, 1_000_000, t0); d.Action != BehaviorWarn || d.Metric != "total_tokens" {
			t.Fatalf("40M total = %+v, want WARN (total_tokens)", d)
		}
		// Subsequent token update still < 100% total and < 80% uncached -> must return NONE (no spam).
		if d := g.OnTokens("conv-tok-indep", 2_000_000, 1_000_000, t0.Add(time.Minute)); d.Action != BehaviorNone {
			t.Fatalf("42M total / 2M uncached = %+v, want NONE", d)
		}
		// Now uncached crosses 80% (4M / 5M) while total is 45M (< 50M) -> MUST emit uncached_tokens WARN without shadowing!
		if d := g.OnTokens("conv-tok-indep", 3_000_000, 2_000_000, t0.Add(2*time.Minute)); d.Action != BehaviorWarn || d.Metric != "uncached_tokens" {
			t.Fatalf("45M total / 4M uncached = %+v, want WARN (uncached_tokens)", d)
		}
		// Subsequent update < 100% on both -> must NOT spam either warning again.
		if d := g.OnTokens("conv-tok-indep", 1_000_000, 500_000, t0.Add(3*time.Minute)); d.Action != BehaviorNone {
			t.Fatalf("46M total / 4.5M uncached = %+v, want NONE", d)
		}
		// Hitting 100% uncached still pauses.
		if d := g.OnTokens("conv-tok-indep", 500_000, 500_000, t0.Add(4*time.Minute)); d.Action != BehaviorPause || d.Metric != "uncached_tokens" {
			t.Fatalf("46.5M total / 5M uncached = %+v, want PAUSE (uncached_tokens)", d)
		}
	})

	t.Run("100pct_pause_beats_80pct_warn", func(t *testing.T) {
		g := NewBehaviorGuard(cfg)
		if d := g.OnTokens("conv-prio", 39_000_000, 3_900_000, t0); d.Action != BehaviorNone {
			t.Fatalf("initial = %+v, want NONE", d)
		}
		// Crosses 80% total (40M) AND 100% uncached (5M) simultaneously -> PAUSE wins.
		if d := g.OnTokens("conv-prio", 1_000_000, 1_100_000, t0.Add(time.Minute)); d.Action != BehaviorPause || d.Metric != "uncached_tokens" {
			t.Fatalf("expected PAUSE priority over 80%% WARN, got %+v", d)
		}
	})
}
