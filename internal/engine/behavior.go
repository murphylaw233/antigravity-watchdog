package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
)

// DefaultLeaseTTL caps the maximum active duration attributed to a single invocation
// when a Stop hook is missed due to a crash or hang (Spec 5.1.5).
const DefaultLeaseTTL = 600 * time.Second

const noProgressWarnInvocations = 20

// BehaviorAction specifies the Domain C soft guardrail intervention.
type BehaviorAction string

const (
	BehaviorNone     BehaviorAction = "NONE"
	BehaviorWarn     BehaviorAction = "WARN"
	BehaviorForceAsk BehaviorAction = "FORCE_ASK"
	BehaviorPause    BehaviorAction = "PAUSE"
)

// BehaviorDecision represents the outcome of evaluating a Domain C guardrail rule.
type BehaviorDecision struct {
	Action BehaviorAction
	Reason string
	Metric string
	Count  int
}

type convTracker struct {
	inFlight      bool
	inFlightSince time.Time

	accumulatedActive        time.Duration
	progressAnchorActive     time.Duration
	invocations              int
	invocationsSinceProgress int
	totalTokens              int64
	uncachedTokens           int64

	paused      bool
	pauseReason string
	pauseMetric string

	toolCalls          map[string][]time.Time
	toolStreaks        map[string]int
	toolLastAskStreak  map[string]int
	toolLastWarnStreak map[string]int
	seenCmdSinceEdit   map[string]bool
	failedCmds         map[string]bool
	lastRunCmdFP       string

	warnedTick map[string]bool
	override   state.ConversationOverride
}

// BehaviorGuard implements Domain C per-conversation soft behavioral guardrails.
// It never triggers global WFP network blocking.
type BehaviorGuard struct {
	mu                  sync.Mutex
	cfg                 config.BehaviorGuardConfig
	convs               map[string]*convTracker
	cfgIgnoredTools     map[string]bool
	runtimeIgnoredTools map[string]bool
	runtimeIgnoredConvs map[string]bool
}

// NewBehaviorGuard creates a BehaviorGuard configured by cfg.
func NewBehaviorGuard(cfg config.BehaviorGuardConfig) *BehaviorGuard {
	cfgIgnored := make(map[string]bool, len(cfg.IgnoredRepeatTools))
	for _, tool := range cfg.IgnoredRepeatTools {
		norm := normalizeToolName(tool)
		if norm != "" {
			cfgIgnored[norm] = true
		}
	}
	return &BehaviorGuard{
		cfg:                 cfg,
		convs:               make(map[string]*convTracker),
		cfgIgnoredTools:     cfgIgnored,
		runtimeIgnoredTools: make(map[string]bool),
		runtimeIgnoredConvs: make(map[string]bool),
	}
}

func normalizeToolName(toolName string) string {
	return strings.ToLower(strings.TrimSpace(toolName))
}

// SetEnabled updates whether Domain C per-conversation guardrails are active at runtime.
func (g *BehaviorGuard) SetEnabled(enabled bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cfg.Enabled = enabled
}

// Enabled reports whether Domain C per-conversation guardrails are currently active.
func (g *BehaviorGuard) Enabled() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cfg.Enabled
}

// SetRuntimeIgnores replaces the runtime repeat-tool ignore sets from AlertPreferences.
func (g *BehaviorGuard) SetRuntimeIgnores(tools []string, convs map[string]string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	toolSet := make(map[string]bool, len(tools))
	for _, tool := range tools {
		norm := normalizeToolName(tool)
		if norm != "" {
			toolSet[norm] = true
		}
	}
	convSet := make(map[string]bool, len(convs))
	for convID := range convs {
		trimmed := strings.TrimSpace(convID)
		if trimmed != "" {
			convSet[trimmed] = true
		}
	}
	g.runtimeIgnoredTools = toolSet
	g.runtimeIgnoredConvs = convSet
}

func (g *BehaviorGuard) isRepeatIgnoredLocked(convID, toolName string) bool {
	if convID != "" && g.runtimeIgnoredConvs[convID] {
		return true
	}
	norm := normalizeToolName(toolName)
	if norm == "" {
		return false
	}
	return g.cfgIgnoredTools[norm] || g.runtimeIgnoredTools[norm]
}

// CanonicalToolHash computes a deterministic SHA-256 fingerprint for toolName and args.
// encoding/json.Marshal sorts map keys lexicographically recursively across nested maps and slices.
func CanonicalToolHash(toolName string, args map[string]any) string {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		raw = []byte(fmt.Sprintf("%v", args))
	}
	sum := sha256.Sum256([]byte(toolName + "\x00" + string(raw)))
	return hex.EncodeToString(sum[:])
}

// LoadOverrides restores persisted per-conversation budget overrides and no-progress reset anchors.
func (g *BehaviorGuard) LoadOverrides(overrides map[string]state.ConversationOverride) {
	g.mu.Lock()
	defer g.mu.Unlock()

	for convID, ov := range overrides {
		c := g.getOrCreateLocked(convID)
		c.override = ov
		if ov.NoProgressResetAt != "" {
			c.progressAnchorActive = c.accumulatedActive
			c.invocationsSinceProgress = 0
			clear(c.warnedTick)
		}
	}
}

// LoadPaused restores persisted per-conversation paused flags on service startup.
func (g *BehaviorGuard) LoadPaused(paused map[string]state.PausedConversation) {
	g.mu.Lock()
	defer g.mu.Unlock()

	for convID, p := range paused {
		c := g.getOrCreateLocked(convID)
		c.paused = true
		c.pauseReason = p.Reason
		c.pauseMetric = "persisted"
	}
}

// Overrides returns a copy of all per-conversation overrides.
func (g *BehaviorGuard) Overrides() map[string]state.ConversationOverride {
	g.mu.Lock()
	defer g.mu.Unlock()

	out := make(map[string]state.ConversationOverride, len(g.convs))
	for id, c := range g.convs {
		if c.override != (state.ConversationOverride{}) {
			out[id] = c.override
		}
	}
	return out
}

// ActiveDuration returns the cumulative active turn duration for convID up to now,
// excluding idle gaps between Stop and PreInvocation and capping single turns at DefaultLeaseTTL.
func (g *BehaviorGuard) ActiveDuration(convID string, now time.Time) time.Duration {
	now = normalizeTime(now)

	g.mu.Lock()
	defer g.mu.Unlock()

	c, ok := g.convs[convID]
	if !ok {
		return 0
	}
	return c.liveActive(now)
}

// OnInvocationStart tracks a PreInvocation turn start and checks invocation, active-time,
// and no-progress budgets (Ruling 4).
func (g *BehaviorGuard) OnInvocationStart(convID string, at time.Time) BehaviorDecision {
	at = normalizeTime(at)

	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.cfg.Enabled {
		return BehaviorDecision{Action: BehaviorNone}
	}

	c := g.getOrCreateLocked(convID)
	if c.inFlight {
		c.closeTurnLocked(at)
	}
	if c.paused {
		return BehaviorDecision{
			Action: BehaviorPause,
			Reason: c.pauseReason,
			Metric: c.pauseMetric,
		}
	}

	c.invocations++
	c.invocationsSinceProgress++
	c.inFlight = true
	c.inFlightSince = at

	if d := g.evaluateTimeAndCountLocked(c, at, false); d.Action != BehaviorNone {
		if d.Action == BehaviorPause {
			c.paused = true
			c.pauseReason = d.Reason
			c.pauseMetric = d.Metric
			c.inFlight = false
			c.inFlightSince = time.Time{}
		}
		return d
	}
	return BehaviorDecision{Action: BehaviorNone}
}

// OnInvocationStop closes an active turn lease and accrues active duration up to DefaultLeaseTTL.
func (g *BehaviorGuard) OnInvocationStop(convID string, at time.Time) {
	at = normalizeTime(at)

	g.mu.Lock()
	defer g.mu.Unlock()

	c, ok := g.convs[convID]
	if !ok || !c.inFlight {
		return
	}
	c.closeTurnLocked(at)
}

// OnToolUse inspects a PreToolUse call for repeat-tool loops and substantive progress.
func (g *BehaviorGuard) OnToolUse(convID, toolName string, args map[string]any, at time.Time) BehaviorDecision {
	at = normalizeTime(at)

	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.cfg.Enabled {
		return BehaviorDecision{Action: BehaviorNone}
	}

	c := g.getOrCreateLocked(convID)
	if c.paused {
		return BehaviorDecision{
			Action: BehaviorPause,
			Reason: c.pauseReason,
			Metric: c.pauseMetric,
		}
	}

	fp := CanonicalToolHash(toolName, args)
	g.updateProgressLocked(c, toolName, fp, at)

	if g.isRepeatIgnoredLocked(convID, toolName) {
		return BehaviorDecision{Action: BehaviorNone}
	}

	askWin := time.Duration(g.cfg.RepeatToolAskWindowSec) * time.Second
	warnWin := time.Duration(g.cfg.RepeatToolWarnWindowSec) * time.Second
	maxWin := askWin
	if warnWin > maxWin {
		maxWin = warnWin
	}

	if maxWin > 0 {
		history := pruneTimestamps(c.toolCalls[fp], at, maxWin)
		history = append(history, at)
		c.toolCalls[fp] = history

		if len(history) <= 1 {
			c.toolStreaks[fp] = 1
			delete(c.toolLastAskStreak, fp)
			delete(c.toolLastWarnStreak, fp)
		} else {
			c.toolStreaks[fp]++
		}
		streak := c.toolStreaks[fp]

		if g.cfg.RepeatToolAskCount > 0 && askWin > 0 {
			if askWinCount := countInWindow(history, at, askWin); askWinCount >= g.cfg.RepeatToolAskCount {
				last := c.toolLastAskStreak[fp]
				if last == 0 {
					displayCount := askWinCount
					c.toolStreaks[fp] = displayCount
					c.toolLastAskStreak[fp] = displayCount
					return BehaviorDecision{
						Action: BehaviorForceAsk,
						Reason: fmt.Sprintf("%d秒内重复调用 %q 已达 %d 次", g.cfg.RepeatToolAskWindowSec, toolName, displayCount),
						Metric: "repeat_tool",
						Count:  displayCount,
					}
				}
				if streak-last >= g.cfg.RepeatToolAskCount {
					c.toolLastAskStreak[fp] = streak
					return BehaviorDecision{
						Action: BehaviorForceAsk,
						Reason: fmt.Sprintf("%d秒内重复调用 %q 已达 %d 次", g.cfg.RepeatToolAskWindowSec, toolName, streak),
						Metric: "repeat_tool",
						Count:  streak,
					}
				}
				return BehaviorDecision{Action: BehaviorNone}
			}
		}
		if g.cfg.RepeatToolWarnCount > 0 && warnWin > 0 {
			if warnWinCount := countInWindow(history, at, warnWin); warnWinCount >= g.cfg.RepeatToolWarnCount {
				last := c.toolLastWarnStreak[fp]
				if last == 0 {
					displayCount := warnWinCount
					c.toolLastWarnStreak[fp] = streak
					return BehaviorDecision{
						Action: BehaviorWarn,
						Reason: fmt.Sprintf("%d秒内重复调用 %q 已达 %d 次", g.cfg.RepeatToolWarnWindowSec, toolName, displayCount),
						Metric: "repeat_tool",
						Count:  displayCount,
					}
				}
				if streak-last >= g.cfg.RepeatToolWarnCount {
					c.toolLastWarnStreak[fp] = streak
					return BehaviorDecision{
						Action: BehaviorWarn,
						Reason: fmt.Sprintf("%d秒内重复调用 %q 已达 %d 次", g.cfg.RepeatToolWarnWindowSec, toolName, streak),
						Metric: "repeat_tool",
						Count:  streak,
					}
				}
			}
		}
	}

	return BehaviorDecision{Action: BehaviorNone}
}

// OnToolFailure marks the conversation's most recent run_command fingerprint as failed
// so repeating the identical failed command does not reset the no-progress timer.
func (g *BehaviorGuard) OnToolFailure(convID string, at time.Time) {
	_ = normalizeTime(at)

	g.mu.Lock()
	defer g.mu.Unlock()

	c, ok := g.convs[convID]
	if !ok || c.lastRunCmdFP == "" {
		return
	}
	c.failedCmds[c.lastRunCmdFP] = true
}

// OnTokens accumulates per-turn total and uncached token counts and checks dual token budgets.
func (g *BehaviorGuard) OnTokens(convID string, total, uncached int64, at time.Time) BehaviorDecision {
	at = normalizeTime(at)

	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.cfg.Enabled {
		return BehaviorDecision{Action: BehaviorNone}
	}

	c := g.getOrCreateLocked(convID)
	if total > 0 {
		c.totalTokens += total
	}
	if uncached > 0 {
		c.uncachedTokens += uncached
	}
	if c.paused {
		return BehaviorDecision{
			Action: BehaviorPause,
			Reason: c.pauseReason,
			Metric: c.pauseMetric,
		}
	}

	if d := g.evaluateTokenBudgetsLocked(c); d.Action != BehaviorNone {
		if d.Action == BehaviorPause {
			c.paused = true
			c.pauseReason = d.Reason
			c.pauseMetric = d.Metric
			c.closeTurnLocked(at)
		}
		return d
	}
	return BehaviorDecision{Action: BehaviorNone}
}

// Tick sweeps all conversations, reclaims expired turn leases at DefaultLeaseTTL, and
// evaluates time-based active budget and no-progress guardrails.
func (g *BehaviorGuard) Tick(now time.Time) map[string]BehaviorDecision {
	now = normalizeTime(now)

	g.mu.Lock()
	defer g.mu.Unlock()

	decisions := make(map[string]BehaviorDecision)
	for convID, c := range g.convs {
		if c.inFlight && now.Sub(c.inFlightSince) >= DefaultLeaseTTL {
			c.closeTurnLocked(now)
		}
		if !g.cfg.Enabled || c.paused {
			continue
		}
		d := g.evaluateTimeAndCountLocked(c, now, true)
		switch d.Action {
		case BehaviorPause:
			c.accumulatedActive = c.liveActive(now)
			c.inFlight = false
			c.inFlightSince = time.Time{}
			c.paused = true
			c.pauseReason = d.Reason
			c.pauseMetric = d.Metric
			decisions[convID] = d
		case BehaviorWarn:
			decisions[convID] = d
		}
	}
	return decisions
}

// ResumeConversation unpauses convID, resets its no-progress timer, and optionally
// extends all enabled budgets by cfg.BudgetExtendRatio.
func (g *BehaviorGuard) ResumeConversation(convID string, grantExtra bool, at time.Time) state.ConversationOverride {
	at = normalizeTime(at)

	g.mu.Lock()
	defer g.mu.Unlock()

	c := g.getOrCreateLocked(convID)
	if grantExtra {
		if g.cfg.BudgetMaxActiveMin > 0 {
			c.override.ExtraActiveMin += float64(g.cfg.BudgetMaxActiveMin) * g.cfg.BudgetExtendRatio
		}
		if g.cfg.BudgetMaxInvocations > 0 {
			c.override.ExtraInvocations += int(math.Ceil(float64(g.cfg.BudgetMaxInvocations) * g.cfg.BudgetExtendRatio))
		}
		if g.cfg.BudgetMaxTotalTokens > 0 {
			c.override.ExtraTotalTokens += int64(float64(g.cfg.BudgetMaxTotalTokens) * g.cfg.BudgetExtendRatio)
		}
		if g.cfg.BudgetMaxUncachedTokens > 0 {
			c.override.ExtraUncachedTokens += int64(float64(g.cfg.BudgetMaxUncachedTokens) * g.cfg.BudgetExtendRatio)
		}
	}

	c.override.NoProgressResetAt = at.UTC().Format(time.RFC3339)
	c.paused = false
	c.pauseReason = ""
	c.pauseMetric = ""
	c.progressAnchorActive = c.liveActive(at)
	c.invocationsSinceProgress = 0
	clear(c.warnedTick)

	return c.override
}

func (g *BehaviorGuard) getOrCreateLocked(convID string) *convTracker {
	c, ok := g.convs[convID]
	if !ok {
		c = &convTracker{
			toolCalls:          make(map[string][]time.Time),
			toolStreaks:        make(map[string]int),
			toolLastAskStreak:  make(map[string]int),
			toolLastWarnStreak: make(map[string]int),
			seenCmdSinceEdit:   make(map[string]bool),
			failedCmds:         make(map[string]bool),
			warnedTick:         make(map[string]bool),
		}
		g.convs[convID] = c
	}
	return c
}

func (g *BehaviorGuard) updateProgressLocked(c *convTracker, toolName, fp string, at time.Time) {
	switch toolName {
	case "write_file", "edit_file":
		c.resetProgressLocked(at)
		clear(c.seenCmdSinceEdit)
		clear(c.failedCmds)
		c.lastRunCmdFP = ""
	case "run_command":
		c.lastRunCmdFP = fp
		if !c.seenCmdSinceEdit[fp] && !c.failedCmds[fp] {
			c.seenCmdSinceEdit[fp] = true
			c.resetProgressLocked(at)
		}
	}
}

func (c *convTracker) resetProgressLocked(at time.Time) {
	c.progressAnchorActive = c.liveActive(at)
	c.invocationsSinceProgress = 0
	delete(c.warnedTick, "no_progress")
}

func (c *convTracker) closeTurnLocked(at time.Time) {
	if !c.inFlight {
		return
	}
	elapsed := at.Sub(c.inFlightSince)
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed > DefaultLeaseTTL {
		elapsed = DefaultLeaseTTL
	}
	c.accumulatedActive += elapsed
	c.inFlight = false
	c.inFlightSince = time.Time{}
}

func (c *convTracker) liveActive(now time.Time) time.Duration {
	total := c.accumulatedActive
	if c.inFlight {
		elapsed := now.Sub(c.inFlightSince)
		if elapsed < 0 {
			elapsed = 0
		}
		if elapsed > DefaultLeaseTTL {
			elapsed = DefaultLeaseTTL
		}
		total += elapsed
	}
	return total
}

func (g *BehaviorGuard) evaluateTokenBudgetsLocked(c *convTracker) BehaviorDecision {
	maxTotal := g.cfg.BudgetMaxTotalTokens + c.override.ExtraTotalTokens
	maxUncached := g.cfg.BudgetMaxUncachedTokens + c.override.ExtraUncachedTokens

	if g.cfg.BudgetMaxTotalTokens > 0 && c.totalTokens >= maxTotal {
		return BehaviorDecision{
			Action: BehaviorPause,
			Reason: fmt.Sprintf("total token budget exceeded (%d / %d)", c.totalTokens, maxTotal),
			Metric: "total_tokens",
		}
	}
	if g.cfg.BudgetMaxUncachedTokens > 0 && c.uncachedTokens >= maxUncached {
		return BehaviorDecision{
			Action: BehaviorPause,
			Reason: fmt.Sprintf("uncached token budget exceeded (%d / %d)", c.uncachedTokens, maxUncached),
			Metric: "uncached_tokens",
		}
	}

	if g.cfg.BudgetMaxTotalTokens > 0 && reachedRatioInt64(c.totalTokens, maxTotal, 4, 5) && !c.warnedTick["total_tokens"] {
		c.warnedTick["total_tokens"] = true
		return BehaviorDecision{
			Action: BehaviorWarn,
			Reason: fmt.Sprintf("total token usage reached 80%% of budget (%d / %d)", c.totalTokens, maxTotal),
			Metric: "total_tokens",
		}
	}
	if g.cfg.BudgetMaxUncachedTokens > 0 && reachedRatioInt64(c.uncachedTokens, maxUncached, 4, 5) && !c.warnedTick["uncached_tokens"] {
		c.warnedTick["uncached_tokens"] = true
		return BehaviorDecision{
			Action: BehaviorWarn,
			Reason: fmt.Sprintf("uncached token usage reached 80%% of budget (%d / %d)", c.uncachedTokens, maxUncached),
			Metric: "uncached_tokens",
		}
	}
	return BehaviorDecision{Action: BehaviorNone}
}

func (g *BehaviorGuard) evaluateTimeAndCountLocked(c *convTracker, now time.Time, includeTimerWarnings bool) BehaviorDecision {
	active := c.liveActive(now)
	activeSinceProgress := active - c.progressAnchorActive
	if activeSinceProgress < 0 {
		activeSinceProgress = 0
	}

	maxInv := g.cfg.BudgetMaxInvocations + c.override.ExtraInvocations
	maxActiveDur := time.Duration((float64(g.cfg.BudgetMaxActiveMin) + c.override.ExtraActiveMin) * float64(time.Minute))

	if g.cfg.BudgetMaxInvocations > 0 && c.invocations >= maxInv {
		return BehaviorDecision{
			Action: BehaviorPause,
			Reason: fmt.Sprintf("invocation budget exceeded (%d / %d)", c.invocations, maxInv),
			Metric: "invocations",
		}
	}
	if g.cfg.BudgetMaxActiveMin > 0 && active >= maxActiveDur {
		return BehaviorDecision{
			Action: BehaviorPause,
			Reason: fmt.Sprintf("active turn budget exceeded (%.1fm / %.1fm)", active.Minutes(), maxActiveDur.Minutes()),
			Metric: "active_time",
		}
	}
	if g.cfg.NoProgressPauseMin > 0 && activeSinceProgress >= time.Duration(g.cfg.NoProgressPauseMin)*time.Minute {
		return BehaviorDecision{
			Action: BehaviorPause,
			Reason: fmt.Sprintf("no substantive progress for %.1fm active time", activeSinceProgress.Minutes()),
			Metric: "no_progress",
		}
	}

	if g.cfg.BudgetMaxInvocations > 0 && reachedRatioInt64(int64(c.invocations), int64(maxInv), 4, 5) && !c.warnedTick["invocations"] {
		c.warnedTick["invocations"] = true
		return BehaviorDecision{
			Action: BehaviorWarn,
			Reason: fmt.Sprintf("invocations reached 80%% of budget (%d / %d)", c.invocations, maxInv),
			Metric: "invocations",
		}
	}
	if !includeTimerWarnings {
		return BehaviorDecision{Action: BehaviorNone}
	}
	if g.cfg.BudgetMaxActiveMin > 0 && reachedRatioInt64(int64(active), int64(maxActiveDur), 4, 5) && !c.warnedTick["active_time"] {
		c.warnedTick["active_time"] = true
		return BehaviorDecision{
			Action: BehaviorWarn,
			Reason: fmt.Sprintf("active turn time reached 80%% of budget (%.1fm / %.1fm)", active.Minutes(), maxActiveDur.Minutes()),
			Metric: "active_time",
		}
	}
	if g.cfg.NoProgressWarnMin > 0 &&
		activeSinceProgress >= time.Duration(g.cfg.NoProgressWarnMin)*time.Minute &&
		c.invocationsSinceProgress > noProgressWarnInvocations &&
		!c.warnedTick["no_progress"] {
		c.warnedTick["no_progress"] = true
		return BehaviorDecision{
			Action: BehaviorWarn,
			Reason: fmt.Sprintf("no substantive progress for %.1fm across %d invocations", activeSinceProgress.Minutes(), c.invocationsSinceProgress),
			Metric: "no_progress",
		}
	}

	return BehaviorDecision{Action: BehaviorNone}
}

func reachedRatioInt64(used, limit, num, den int64) bool {
	if limit <= 0 || used <= 0 || den <= 0 {
		return false
	}
	if used > math.MaxInt64/den || limit > math.MaxInt64/num {
		return float64(used) >= float64(limit)*(float64(num)/float64(den))
	}
	return used*den >= limit*num
}

func pruneTimestamps(items []time.Time, now time.Time, window time.Duration) []time.Time {
	if window <= 0 {
		return nil
	}
	kept := items[:0]
	for _, ts := range items {
		if diff := now.Sub(ts); diff >= 0 && diff < window {
			kept = append(kept, ts)
		}
	}
	return kept
}

func countInWindow(items []time.Time, now time.Time, window time.Duration) int {
	if window <= 0 {
		return 0
	}
	count := 0
	for _, ts := range items {
		if diff := now.Sub(ts); diff >= 0 && diff < window {
			count++
		}
	}
	return count
}
