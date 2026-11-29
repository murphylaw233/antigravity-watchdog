package engine

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/ipc"
	"github.com/murphylaw233/antigravity-watchdog/internal/probe"
	"github.com/murphylaw233/antigravity-watchdog/internal/procnet"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
	"github.com/murphylaw233/antigravity-watchdog/internal/transcript"
	"github.com/murphylaw233/antigravity-watchdog/internal/wfp"
	"golang.org/x/sys/windows"
)

const (
	// Toast severity levels passed to Notifier.NotifyToast.
	ToastLevelInfo     = "info"
	ToastLevelWarn     = "warn"
	ToastLevelCritical = "critical"

	defaultProbeActiveInterval = 8 * time.Second
	defaultProbeIdleInterval   = 60 * time.Second
	defaultProbeTimeout        = 6 * time.Second
	defaultChurnWindow         = 30 * time.Second
	tailerScanInterval         = 5 * time.Second
	procnetCheckInterval       = 3 * time.Second
	activeCoolDownWindow       = 60 * time.Second
	minTrayStaleThreshold      = 16 * time.Second
	maxRecordedProbeErrors     = 10
	maxAlertRingSize           = 32
)

// Notifier emits desktop toast notifications for state transitions and guardrail alerts.
type Notifier interface {
	NotifyToast(level, title, body string)
}

type nopNotifier struct{}

func (nopNotifier) NotifyToast(string, string, string) {}

// ProcNet abstracts process enumeration and non-loopback IPv4 TCP inspection for testing.
type ProcNet interface {
	FindLanguageServer(exeName string) ([]procnet.ServerProcess, error)
	ListNonLoopbackTCP4(pid uint32) ([]procnet.TCPEntry, error)
}

type osProcNet struct{}

func (osProcNet) FindLanguageServer(exeName string) ([]procnet.ServerProcess, error) {
	return procnet.FindLanguageServer(exeName)
}

func (osProcNet) ListNonLoopbackTCP4(pid uint32) ([]procnet.TCPEntry, error) {
	return procnet.ListNonLoopbackTCP4(pid)
}

// ProbeRunner executes a zero-quota upstream HTTPS/TLS reachability check.
type ProbeRunner interface {
	Check(ctx context.Context) (reachable bool, errSummary string)
}

// ProbeFunc adapts a function into a ProbeRunner.
type ProbeFunc func(ctx context.Context) (reachable bool, errSummary string)

// Check implements ProbeRunner.
func (f ProbeFunc) Check(ctx context.Context) (bool, string) {
	return f(ctx)
}

type defaultProbeRunner struct {
	cfg config.Config
}

func (r *defaultProbeRunner) Check(ctx context.Context) (bool, string) {
	var proxyURL *url.URL
	if sid := strings.TrimSpace(r.cfg.UserSID); sid != "" {
		if u, err := probe.ReadUserProxyFromHKU(sid); err == nil {
			proxyURL = u
		}
	}
	timeout := time.Duration(r.cfg.Probe.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	return probe.CheckEndpoints(ctx, r.cfg.Probe.Endpoints, proxyURL, timeout)
}

// CoordinatorDeps supplies injectable OS/IO dependencies and deterministic clocks to Coordinator.
type CoordinatorDeps struct {
	WFP      wfp.Gate
	ProcNet  ProcNet
	Probe    ProbeRunner
	Notifier Notifier
	Tailer   *transcript.Tailer
	NowFn    func() time.Time
	BootTime time.Time
}

type convMeta struct {
	Workspace     string
	LastUserInput string
}

type inFlightEntry struct {
	startedAt         time.Time
	lastLeaseAt       time.Time
	lastActivityAt    time.Time
	transcriptPath    string
	stallFaultEmitted bool
}

// Coordinator orchestrates the four detection channels, three decoupled state machines,
// atomic state/incident persistence, and two-stage braking (Hook latch + WFP dynamic gate).
type Coordinator struct {
	mu sync.Mutex

	cfg          config.Config
	dataDir      string
	statePath    string
	incidentsDir string
	logPath      string

	wfp         wfp.Gate
	procNet     ProcNet
	probeRunner ProbeRunner
	notifier    Notifier
	tailer      *transcript.Tailer
	nowFn       func() time.Time
	bootTime    time.Time

	breaker      *NetworkBreaker
	behavior     *BehaviorGuard
	probeTracker *probe.Tracker
	churnTracker *procnet.ChurnTracker

	inFlight           map[string]*inFlightEntry
	paused             map[string]state.PausedConversation
	lastStepIndex      map[string]int
	convTranscriptPath map[string]string
	convMeta           map[string]convMeta

	lastActivityAt            time.Time
	lastTailerScan            time.Time
	lastProcNetAt             time.Time
	lastTrayProbeAt           time.Time
	lastTrayProbeWasActive    bool
	inFlightWakeGraceDeadline time.Time
	lastProbeAt               time.Time
	probeInFlight             bool
	probeGen                  uint64
	lastProbeOutcome          probe.Outcome
	probeFailCount            int
	probeErrors               []string

	lastChurnCount int

	pendingStage2     bool
	stage2Deadline    time.Time
	lastServerExePath string
	boundExePath      string
	boundPIDs         []uint32
	lastIncidentPath  string
	lastIncident      *state.Incident

	alertPrefs    state.AlertPreferences
	lastToolAlert *state.ToolAlertSummary
	notifiedTrip  map[string]string
	notifiedPause map[string]string
	nextAlertID   uint64
	alertRing     []ipc.ToastAlert
}

// NewCoordinator constructs a Coordinator, restores any persisted state.json without
// auto-engaging WFP on boot, and drains pre-existing transcript lines before monitoring starts.
func NewCoordinator(cfg config.Config, dataDir string, deps CoordinatorDeps) (*Coordinator, error) {
	trimmedDir := strings.TrimSpace(dataDir)
	if trimmedDir == "" {
		return nil, errors.New("dataDir must not be empty")
	}

	nowFn := deps.NowFn
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	bootTime := deps.BootTime.UTC()
	if bootTime.IsZero() {
		bootTime = normalizeTime(nowFn())
	}

	wfpGate := deps.WFP
	if wfpGate == nil {
		wfpGate = wfp.NewDynamicGate()
	}
	pn := deps.ProcNet
	if pn == nil {
		pn = osProcNet{}
	}
	notifier := deps.Notifier
	if notifier == nil {
		notifier = nopNotifier{}
	}
	probeRunner := deps.Probe
	if probeRunner == nil && len(cfg.Probe.Endpoints) > 0 {
		probeRunner = &defaultProbeRunner{cfg: cfg}
	}
	tailer := deps.Tailer
	if tailer == nil {
		brainRoot := ""
		if strings.TrimSpace(cfg.GeminiRoot) != "" {
			brainRoot = filepath.Join(cfg.GeminiRoot, "antigravity", "brain")
		}
		tailer = transcript.NewTailer(brainRoot)
	}

	churnWin := time.Duration(cfg.NetworkBreaker.SocketChurnWindowSec) * time.Second
	if churnWin <= 0 {
		churnWin = defaultChurnWindow
	}

	c := &Coordinator{
		cfg:                cfg,
		dataDir:            trimmedDir,
		statePath:          filepath.Join(trimmedDir, "state.json"),
		incidentsDir:       filepath.Join(trimmedDir, "incidents"),
		logPath:            filepath.Join(trimmedDir, "logs", "watchdog.log"),
		wfp:                wfpGate,
		procNet:            pn,
		probeRunner:        probeRunner,
		notifier:           notifier,
		tailer:             tailer,
		nowFn:              nowFn,
		bootTime:           bootTime,
		breaker:            NewNetworkBreaker(cfg.NetworkBreaker),
		behavior:           NewBehaviorGuard(cfg.BehaviorGuard),
		probeTracker:       probe.NewTracker(cfg.NetworkBreaker.ProbeSustainedFailCount),
		churnTracker:       procnet.NewChurnTracker(churnWin),
		inFlight:           make(map[string]*inFlightEntry),
		paused:             make(map[string]state.PausedConversation),
		lastStepIndex:      make(map[string]int),
		convTranscriptPath: make(map[string]string),
		convMeta:           make(map[string]convMeta),
		notifiedTrip:       make(map[string]string),
		notifiedPause:      make(map[string]string),
	}

	if err := c.restoreInitialState(); err != nil {
		return nil, err
	}
	c.drainInitialTranscripts()

	return c, nil
}

func (c *Coordinator) restoreInitialState() error {
	st, err := state.Load(c.statePath)
	if err != nil {
		if isFileNotExist(err) {
			return nil
		}
		return fmt.Errorf("load initial state: %w", err)
	}

	c.breaker.RestoreState(st)
	c.behavior.LoadOverrides(st.ConversationOverrides)
	c.behavior.LoadPaused(st.PausedConversations)
	c.alertPrefs = cloneAlertPrefs(st.AlertPreferences)
	c.lastToolAlert = cloneToolAlert(st.LastToolAlert)
	c.behavior.SetRuntimeIgnores(c.alertPrefs.IgnoredTools, c.alertPrefs.IgnoredConversations)

	for convID, p := range st.PausedConversations {
		c.paused[convID] = p
	}

	effectiveBG := c.effectiveBehaviorGuardEnabledLocked()
	c.behavior.SetEnabled(effectiveBG)
	needSave := false
	if !effectiveBG && len(c.paused) > 0 {
		for convID := range c.paused {
			c.behavior.ResumeConversation(convID, false, c.bootTime)
		}
		clear(c.paused)
		needSave = true
	}

	for convID, inf := range st.InFlightConversations {
		startedAt := c.bootTime
		if inf.StartedAt != "" {
			if parsed, parseErr := time.Parse(time.RFC3339Nano, inf.StartedAt); parseErr == nil {
				startedAt = parsed.UTC()
			}
		}
		c.inFlight[convID] = &inFlightEntry{
			startedAt:      startedAt,
			lastLeaseAt:    startedAt,
			lastActivityAt: c.bootTime,
			transcriptPath: inf.TranscriptPath,
		}
		if inf.TranscriptPath != "" {
			c.convTranscriptPath[convID] = inf.TranscriptPath
			c.tailer.RegisterFile(convID, inf.TranscriptPath)
		}
	}

	// Cold-start while TRIPPED keeps Stage 1 latched and never auto-engages WFP.
	if st.GlobalState == state.StateTripped {
		c.lastIncidentPath = findIncidentPath(c.incidentsDir, st.TripID)
		if st.WFPGateActive {
			needSave = true
		}
	}
	if needSave {
		c.saveStateLocked(c.bootTime)
	}
	return nil
}

func (c *Coordinator) drainInitialTranscripts() {
	if err := c.tailer.ScanActiveFiles(c.bootTime); err != nil {
		c.appendLogLocked(c.bootTime, "WARN", fmt.Sprintf("initial transcript scan failed: %v", err))
	}
	c.lastTailerScan = c.bootTime

	events, err := c.tailer.Poll()
	if err != nil {
		c.appendLogLocked(c.bootTime, "WARN", fmt.Sprintf("initial transcript drain failed: %v", err))
	}
	for _, ev := range events {
		if ev.ConversationID != "" && ev.StepIndex > c.lastStepIndex[ev.ConversationID] {
			c.lastStepIndex[ev.ConversationID] = ev.StepIndex
		}
	}
}

// HandleIPC routes any supported ipc.Message to the appropriate coordinator handler.
func (c *Coordinator) HandleIPC(msg ipc.Message) ipc.Reply {
	switch msg.Op {
	case ipc.OpHookEvent:
		return c.HandleHookEvent(msg)
	case ipc.OpProbeReport:
		if msg.Probe == nil {
			return ipc.Reply{OK: false, Error: "missing probe payload"}
		}
		c.HandleProbeReport(*msg.Probe)
		st := c.StateSnapshot()
		return ipc.Reply{OK: true, State: &st}
	case ipc.OpStatus, ipc.OpTrip, ipc.OpUnlock, ipc.OpResumeConversation, ipc.OpUpdateAlertPrefs:
		return c.HandleControl(msg)
	default:
		return ipc.Reply{OK: false, Error: fmt.Sprintf("unknown op %q", msg.Op)}
	}
}

// HandleHookEvent processes Channel 1 hook invocations from ag-hook.exe.
func (c *Coordinator) HandleHookEvent(msg ipc.Message) ipc.Reply {
	if msg.Hook == nil {
		return ipc.Reply{OK: false, Error: "missing hook payload"}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := normalizeTime(c.nowFn())
	h := msg.Hook
	convID := strings.TrimSpace(h.ConversationID)
	if convID != "" {
		c.recordConvMetaLocked(convID, h)
	}

	if h.TranscriptPath != "" {
		c.tailer.RegisterFile(convID, h.TranscriptPath)
		if convID != "" {
			c.convTranscriptPath[convID] = h.TranscriptPath
		}
	}

	c.lastActivityAt = now
	if convID != "" {
		if entry, ok := c.inFlight[convID]; ok {
			entry.lastActivityAt = now
			entry.stallFaultEmitted = false
			if h.TranscriptPath != "" {
				entry.transcriptPath = h.TranscriptPath
			}
		}
	}

	switch h.HookEventName {
	case "SessionStart":
		return ipc.Reply{OK: true, Decision: ipc.DecisionAllow}

	case "PreInvocation":
		return c.handlePreInvocationLocked(convID, h.TranscriptPath, now)

	case "PostInvocation":
		return c.handlePostInvocationLocked(convID, now)

	case "PreToolUse":
		return c.handlePreToolUseLocked(convID, h.ToolCall, now)

	case "Stop":
		return c.handleStopLocked(convID, h.Error, now)

	default:
		return ipc.Reply{OK: true, Decision: ipc.DecisionAllow}
	}
}

func (c *Coordinator) handlePreInvocationLocked(convID, transcriptPath string, now time.Time) ipc.Reply {
	if c.breaker.State() == state.StateTripped {
		snap := c.breaker.Snapshot()
		return ipc.Reply{
			OK:             true,
			Decision:       ipc.DecisionTerminate,
			SuppressInject: c.shouldSuppressTripInjectLocked(convID, snap.TripID),
			TripID:         snap.TripID,
			Reason:         snap.TripReason,
		}
	}

	if convID != "" {
		if p, paused := c.paused[convID]; paused {
			rep := c.pausedTerminateReply(p.Reason)
			rep.SuppressInject = c.shouldSuppressPauseInjectLocked(convID, p.PausedAt)
			return rep
		}

		dec := c.behavior.OnInvocationStart(convID, now)
		if dec.Action == BehaviorPause {
			delete(c.inFlight, convID)
			c.pauseConversationLocked(convID, dec.Reason, now)
			c.notifiedPause[convID] = nonEmptyOrDefault(c.paused[convID].PausedAt, "paused")
			return c.pausedTerminateReply(dec.Reason)
		}
		if dec.Action == BehaviorWarn {
			if c.alertPrefs.MuteBehaviorAlerts {
				c.appendLogLocked(now, "INFO", fmt.Sprintf("MUTED behavior_warn conv_id=%q metric=%s reason=%q", convID, dec.Metric, dec.Reason))
			} else {
				c.notifyToastLocked(now, ToastLevelWarn, "Watchdog 行为护栏预警", fmt.Sprintf("%s\n%s", c.formatConvLabelLocked(convID), dec.Reason))
			}
		}

		wasEmpty := len(c.inFlight) == 0
		path := transcriptPath
		if path == "" {
			path = c.convTranscriptPath[convID]
		}
		c.inFlight[convID] = &inFlightEntry{
			startedAt:      now,
			lastLeaseAt:    now,
			lastActivityAt: now,
			transcriptPath: path,
		}
		if wasEmpty && !c.lastTrayProbeAt.IsZero() && !c.lastTrayProbeWasActive {
			c.inFlightWakeGraceDeadline = now.Add(c.trayWakeGraceDuration())
		}
		c.saveStateLocked(now)
	}

	return ipc.Reply{OK: true, Decision: ipc.DecisionAllow}
}

func (c *Coordinator) handlePostInvocationLocked(convID string, now time.Time) ipc.Reply {
	if c.breaker.State() == state.StateTripped {
		snap := c.breaker.Snapshot()
		return ipc.Reply{
			OK:             true,
			Decision:       ipc.DecisionTerminate,
			SuppressInject: c.shouldSuppressTripInjectLocked(convID, snap.TripID),
			TripID:         snap.TripID,
			Reason:         snap.TripReason,
		}
	}

	if convID != "" {
		if p, paused := c.paused[convID]; paused {
			rep := c.pausedTerminateReply(p.Reason)
			rep.SuppressInject = c.shouldSuppressPauseInjectLocked(convID, p.PausedAt)
			return rep
		}
		if entry, ok := c.inFlight[convID]; ok {
			entry.lastLeaseAt = now
			entry.lastActivityAt = now
		}
	}
	return ipc.Reply{OK: true, Decision: ipc.DecisionAllow}
}

func (c *Coordinator) handlePreToolUseLocked(convID string, tc *ipc.ToolCall, now time.Time) ipc.Reply {
	if c.breaker.State() == state.StateTripped {
		snap := c.breaker.Snapshot()
		return ipc.Reply{
			OK:       true,
			Decision: ipc.DecisionDeny,
			TripID:   snap.TripID,
			Reason:   "[Watchdog 已熔断] 任务已锁定，请手动解锁后再继续。",
		}
	}

	if convID != "" {
		if _, paused := c.paused[convID]; paused {
			return ipc.Reply{
				OK:       true,
				Decision: ipc.DecisionDeny,
				Reason:   "该任务已触发单任务保护暂停，请确认后解除。",
			}
		}
		if entry, ok := c.inFlight[convID]; ok {
			entry.lastLeaseAt = now
			entry.lastActivityAt = now
		}
		if tc != nil {
			dec := c.behavior.OnToolUse(convID, tc.Name, tc.Args, now)
			switch dec.Action {
			case BehaviorForceAsk, BehaviorWarn:
				if c.alertPrefs.MuteBehaviorAlerts {
					c.appendLogLocked(now, "INFO", fmt.Sprintf("MUTED repeat_tool conv_id=%q tool=%q count=%d", convID, tc.Name, dec.Count))
					return ipc.Reply{OK: true, Decision: ipc.DecisionAllow}
				}
				label := c.formatConvLabelLocked(convID)
				menuLabel := c.formatConvMenuLabelLocked(convID)
				c.lastToolAlert = &state.ToolAlertSummary{
					ConversationID: convID,
					Label:          menuLabel,
					ToolName:       tc.Name,
					Count:          dec.Count,
					Reason:         dec.Reason,
					At:             now.UTC().Format(time.RFC3339),
				}
				c.saveStateLocked(now)
				c.appendLogLocked(now, "WARN", fmt.Sprintf("REPEAT_TOOL action=%s conv_id=%q label=%q tool=%q count=%d reason=%q", dec.Action, convID, menuLabel, tc.Name, dec.Count, dec.Reason))
				title := "Watchdog 工具调用预警"
				if dec.Action == BehaviorForceAsk {
					title = "Watchdog 重复工具调用确认"
				}
				c.notifyAlertLocked(now, ipc.ToastAlert{
					Level:          ToastLevelWarn,
					Title:          title,
					Body:           fmt.Sprintf("%s\n%s", label, dec.Reason),
					Metric:         dec.Metric,
					ConversationID: convID,
					ConvLabel:      menuLabel,
					ToolName:       tc.Name,
				})
				if dec.Action == BehaviorForceAsk {
					return ipc.Reply{
						OK:       true,
						Decision: ipc.DecisionForceAsk,
						Reason:   fmt.Sprintf("[Watchdog] %s（%s）", dec.Reason, label),
					}
				}
			}
		}
	}

	return ipc.Reply{OK: true, Decision: ipc.DecisionAllow}
}

func (c *Coordinator) handleStopLocked(convID string, hookErr any, now time.Time) ipc.Reply {
	if convID != "" {
		_, wasInFlight := c.inFlight[convID]
		delete(c.inFlight, convID)
		if len(c.inFlight) == 0 {
			c.inFlightWakeGraceDeadline = time.Time{}
		}
		c.behavior.OnInvocationStop(convID, now)

		if errText := formatHookError(hookErr); errText != "" && !strings.HasPrefix(errText, "[Watchdog") {
			c.behavior.OnToolFailure(convID, now)
		}
		if wasInFlight {
			c.saveStateLocked(now)
		}
	}
	return ipc.Reply{OK: true}
}

// HandleProbeReport ingests an active upstream HTTPS probe report from the user-session tray.
func (c *Coordinator) HandleProbeReport(rep ipc.ProbeReport) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := normalizeTime(c.nowFn())
	c.probeGen++
	c.lastTrayProbeAt = now
	c.lastTrayProbeWasActive = len(c.inFlight) > 0 ||
		c.breaker.State() == state.StateDegraded ||
		(!c.lastActivityAt.IsZero() && now.Sub(c.lastActivityAt) <= activeCoolDownWindow)
	c.inFlightWakeGraceDeadline = time.Time{}
	c.lastProbeAt = now
	c.recordProbeResultLocked(now, rep.Reachable, rep.ErrorSummary)
}

func (c *Coordinator) recordProbeResultLocked(now time.Time, reachable bool, errSummary string) {
	hasInFlight := len(c.inFlight) > 0
	outcome := c.probeTracker.RecordWithSummary(reachable, hasInFlight, errSummary)
	c.lastProbeOutcome = outcome

	if outcome.Reachable {
		if c.breaker.State() == state.StateNormal {
			c.probeFailCount = 0
			c.probeErrors = nil
		}
		return
	}

	c.probeFailCount++
	if trimmed := strings.TrimSpace(errSummary); trimmed != "" {
		if len(c.probeErrors) == 0 || c.probeErrors[len(c.probeErrors)-1] != trimmed {
			c.probeErrors = append(c.probeErrors, trimmed)
			if len(c.probeErrors) > maxRecordedProbeErrors {
				c.probeErrors = append([]string(nil), c.probeErrors[len(c.probeErrors)-maxRecordedProbeErrors:]...)
			}
		}
	}

	switch outcome.TransitionSignal {
	case probe.SignalEdgeFail:
		msg := nonEmptyOrDefault(errSummary, "upstream HTTPS probe failed (edge)")
		tr := c.breaker.OnFault(FaultSignal{
			Source:  ChannelProbeEdge,
			Kind:    FaultNetwork,
			Message: msg,
			At:      now,
		})
		c.handleBreakerTransitionLocked(tr, now)
	case probe.SignalSustainedFail:
		msg := nonEmptyOrDefault(errSummary, fmt.Sprintf("upstream HTTPS probe failed %d consecutive times", outcome.ConsecutiveFails))
		tr := c.breaker.OnFault(FaultSignal{
			Source:  ChannelProbeSustained,
			Kind:    FaultNetwork,
			Message: msg,
			At:      now,
		})
		c.handleBreakerTransitionLocked(tr, now)
	}
}

// HandleControl processes status, manual trip, manual unlock, and per-conversation resume requests.
func (c *Coordinator) HandleControl(msg ipc.Message) ipc.Reply {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := normalizeTime(c.nowFn())

	switch msg.Op {
	case ipc.OpStatus:
		st := c.buildStateLocked(now)
		return ipc.Reply{
			OK:            true,
			State:         &st,
			Alerts:        c.alertsSinceLocked(msg.SinceAlertID),
			LatestAlertID: c.nextAlertID,
		}

	case ipc.OpTrip:
		return c.handleManualTripLocked(msg.Reason, now)

	case ipc.OpUnlock:
		return c.handleManualUnlockLocked(msg.Reason, now)

	case ipc.OpResumeConversation:
		return c.handleResumeConversationLocked(msg.ConversationID, msg.GrantExtraBudget, now)

	case ipc.OpUpdateAlertPrefs:
		return c.handleUpdateAlertPrefsLocked(msg.AlertPref, now)

	default:
		return ipc.Reply{OK: false, Error: fmt.Sprintf("unsupported control op %q", msg.Op)}
	}
}

func (c *Coordinator) handleManualTripLocked(reason string, now time.Time) ipc.Reply {
	msg := nonEmptyOrDefault(strings.TrimSpace(reason), "manual emergency stop")
	if c.breaker.State() != state.StateTripped {
		from := c.breaker.State()
		c.breaker.ForceTrip(CategoryManualEmergency, msg, now)
		snap := c.breaker.Snapshot()
		tr := BreakerTransition{
			From:      from,
			To:        state.StateTripped,
			Changed:   true,
			Category:  snap.TripCategory,
			Reason:    snap.TripReason,
			TripID:    snap.TripID,
			StartedAt: snap.DegradedSince,
			TrippedAt: snap.TrippedAt,
			Faults:    snap.RecentFaults,
		}
		c.onTrippedLocked(tr, now)
	} else {
		c.pendingStage2 = false
		c.stage2Deadline = time.Time{}
		if !c.wfp.Active() {
			if killed, err := c.engageWFPLocked(now); err == nil {
				c.saveStateLocked(now)
				c.updateIncidentActionsLocked(true, killed)
			}
		}
	}

	st := c.buildStateLocked(now)
	return ipc.Reply{
		OK:     true,
		TripID: st.TripID,
		Reason: st.TripReason,
		State:  &st,
	}
}

func (c *Coordinator) handleManualUnlockLocked(actorRaw string, now time.Time) ipc.Reply {
	prevSnap := c.breaker.Snapshot()
	incidentPath := c.lastIncidentPath
	if incidentPath == "" && prevSnap.TripID != "" {
		incidentPath = findIncidentPath(c.incidentsDir, prevSnap.TripID)
	}

	if err := c.wfp.Disengage(); err != nil {
		c.appendLogLocked(now, "ERROR", fmt.Sprintf("unlock failed to disengage WFP: %v", err))
		return ipc.Reply{OK: false, Error: fmt.Sprintf("disengage WFP: %v", err)}
	}

	c.pendingStage2 = false
	c.stage2Deadline = time.Time{}
	c.boundExePath = ""
	c.boundPIDs = nil

	pausedIDs := make([]string, 0, len(c.paused))
	for convID := range c.paused {
		pausedIDs = append(pausedIDs, convID)
	}
	sort.Strings(pausedIDs)
	for _, convID := range pausedIDs {
		c.behavior.ResumeConversation(convID, false, now)
	}
	clear(c.paused)
	clear(c.notifiedTrip)
	clear(c.notifiedPause)

	c.breaker.Unlock(now)
	c.probeGen++
	c.probeTracker = probe.NewTracker(c.cfg.NetworkBreaker.ProbeSustainedFailCount)
	c.lastProbeOutcome = probe.Outcome{}
	c.probeFailCount = 0
	c.probeErrors = nil

	churnWin := time.Duration(c.cfg.NetworkBreaker.SocketChurnWindowSec) * time.Second
	if churnWin <= 0 {
		churnWin = defaultChurnWindow
	}
	c.churnTracker = procnet.NewChurnTracker(churnWin)
	c.lastChurnCount = 0
	c.resetStallFaultFlagsLocked()

	actor := nonEmptyOrDefault(strings.TrimSpace(actorRaw), "manual")
	if incidentPath != "" {
		if err := state.MarkIncidentUnlocked(incidentPath, actor, now); err != nil {
			c.appendLogLocked(now, "WARN", fmt.Sprintf("mark incident unlocked %q failed: %v", incidentPath, err))
		}
	}
	c.lastIncidentPath = ""
	c.lastIncident = nil

	c.saveStateLocked(now)
	c.appendLogLocked(now, "AUDIT", fmt.Sprintf("UNLOCK actor=%q previous_trip_id=%q", actor, prevSnap.TripID))
	c.notifyToastLocked(now, ToastLevelInfo, "Watchdog 已解锁", "Watchdog 已手动解锁，可重新在 Antigravity 中发起任务")

	st := c.buildStateLocked(now)
	return ipc.Reply{OK: true, State: &st}
}

func (c *Coordinator) handleResumeConversationLocked(convIDRaw string, grantExtra bool, now time.Time) ipc.Reply {
	convID := strings.TrimSpace(convIDRaw)
	if convID == "" {
		return ipc.Reply{OK: false, Error: "conversation_id must not be empty"}
	}

	c.behavior.ResumeConversation(convID, grantExtra, now)
	delete(c.paused, convID)
	delete(c.notifiedPause, convID)
	c.saveStateLocked(now)
	c.appendLogLocked(now, "AUDIT", fmt.Sprintf("RESUME_CONVERSATION conv_id=%q grant_extra=%v", convID, grantExtra))
	c.notifyToastLocked(now, ToastLevelInfo, "Watchdog 已恢复会话", fmt.Sprintf("%s 已解除暂停（追加预算：%v）", c.formatConvLabelLocked(convID), grantExtra))

	st := c.buildStateLocked(now)
	return ipc.Reply{OK: true, State: &st}
}

// Tick advances periodic monitoring across transcript polling, TTL reclamation,
// Domain C timers, Channel 4 process/socket telemetry, Domain A healing, Stage 2
// escalation, and service-fallback probing (without holding c.mu during network I/O).
func (c *Coordinator) Tick(now time.Time) {
	now = normalizeTime(now)

	c.mu.Lock()
	c.tickLocked(now)
	runner, timeout, epoch, shouldProbe := c.prepareFallbackProbeLocked(now)
	c.mu.Unlock()

	if !shouldProbe {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	reachable, errSummary := runner.Check(ctx)
	cancel()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.probeInFlight = false
	if c.probeGen == epoch {
		c.recordProbeResultLocked(now, reachable, errSummary)
	}
}

func (c *Coordinator) tickLocked(now time.Time) {
	c.pollTranscriptsLocked(now)
	c.reclaimExpiredInFlightLocked(now)
	c.tickBehaviorLocked(now)
	c.tickProcNetLocked(now)

	if tr := c.breaker.Tick(now); tr.Changed {
		c.handleBreakerTransitionLocked(tr, now)
	}

	if c.pendingStage2 && c.breaker.State() == state.StateTripped && !now.Before(c.stage2Deadline) {
		c.pendingStage2 = false
		if len(c.inFlight) > 0 && !c.wfp.Active() {
			if killed, err := c.engageWFPLocked(now); err == nil {
				c.saveStateLocked(now)
				c.updateIncidentActionsLocked(true, killed)
			}
		}
	}
}

func (c *Coordinator) pollTranscriptsLocked(now time.Time) {
	if c.lastTailerScan.IsZero() || now.Sub(c.lastTailerScan) >= tailerScanInterval {
		if err := c.tailer.ScanActiveFiles(now); err != nil {
			c.appendLogLocked(now, "WARN", fmt.Sprintf("transcript scan failed: %v", err))
		}
		c.lastTailerScan = now
	}

	events, err := c.tailer.Poll()
	if err != nil {
		c.appendLogLocked(now, "WARN", fmt.Sprintf("transcript poll error: %v", err))
	}

	for _, ev := range events {
		if ev.Kind == transcript.KindIgnoreSelf {
			continue
		}
		if ev.ConversationID != "" && ev.StepIndex > c.lastStepIndex[ev.ConversationID] {
			c.lastStepIndex[ev.ConversationID] = ev.StepIndex
		}
		if !ev.CreatedAt.IsZero() && ev.CreatedAt.Before(c.bootTime) {
			continue
		}

		c.lastActivityAt = now
		if ev.ConversationID != "" {
			if entry, ok := c.inFlight[ev.ConversationID]; ok {
				entry.lastActivityAt = now
				entry.stallFaultEmitted = false
			}
		}

		evAt := now
		if !ev.CreatedAt.IsZero() {
			evAt = ev.CreatedAt.UTC()
		}

		switch ev.Kind {
		case transcript.KindFatalAuth:
			tr := c.breaker.OnFault(FaultSignal{
				Source:  ChannelTranscript,
				Kind:    FaultFatalAuth,
				ConvID:  ev.ConversationID,
				Message: ev.ErrorText,
				At:      evAt,
			})
			c.handleBreakerTransitionLocked(tr, now)

		case transcript.KindFatalQuota:
			tr := c.breaker.OnFault(FaultSignal{
				Source:  ChannelTranscript,
				Kind:    FaultFatalQuota,
				ConvID:  ev.ConversationID,
				Message: ev.ErrorText,
				At:      evAt,
			})
			c.handleBreakerTransitionLocked(tr, now)

		case transcript.KindNetworkFault:
			tr := c.breaker.OnFault(FaultSignal{
				Source:     ChannelTranscript,
				Kind:       FaultNetwork,
				ConvID:     ev.ConversationID,
				AttemptNum: ev.AttemptNum,
				Message:    ev.ErrorText,
				At:         evAt,
			})
			c.handleBreakerTransitionLocked(tr, now)

		case transcript.KindSuccessTurn:
			tr := c.breaker.OnSuccessTurn(evAt)
			c.handleBreakerTransitionLocked(tr, now)
			if ev.ConversationID != "" {
				dec := c.behavior.OnTokens(ev.ConversationID, ev.TotalTokens(), ev.UncachedTokens(), now)
				c.handleBehaviorDecisionLocked(ev.ConversationID, dec, now)
			}

		case transcript.KindNonNetworkExcluded:
			if ev.ConversationID != "" {
				c.behavior.OnToolFailure(ev.ConversationID, now)
			}
		}
	}
}

func (c *Coordinator) reclaimExpiredInFlightLocked(now time.Time) {
	if len(c.inFlight) == 0 {
		return
	}
	ids := make([]string, 0, len(c.inFlight))
	for convID := range c.inFlight {
		ids = append(ids, convID)
	}
	sort.Strings(ids)

	reclaimed := false
	for _, convID := range ids {
		entry := c.inFlight[convID]
		if now.Sub(entry.lastLeaseAt) >= DefaultLeaseTTL {
			delete(c.inFlight, convID)
			reclaimed = true
			c.appendLogLocked(now, "WARN", fmt.Sprintf("reclaimed orphaned in-flight conversation %q after %s lease TTL", convID, DefaultLeaseTTL))
		}
	}
	if reclaimed {
		if len(c.inFlight) == 0 {
			c.inFlightWakeGraceDeadline = time.Time{}
		}
		c.saveStateLocked(now)
	}
}

func (c *Coordinator) tickBehaviorLocked(now time.Time) {
	decs := c.behavior.Tick(now)
	if len(decs) == 0 {
		return
	}
	ids := make([]string, 0, len(decs))
	for convID := range decs {
		ids = append(ids, convID)
	}
	sort.Strings(ids)

	for _, convID := range ids {
		c.handleBehaviorDecisionLocked(convID, decs[convID], now)
	}
}

func (c *Coordinator) handleBehaviorDecisionLocked(convID string, dec BehaviorDecision, now time.Time) {
	switch dec.Action {
	case BehaviorPause:
		delete(c.inFlight, convID)
		if len(c.inFlight) == 0 {
			c.inFlightWakeGraceDeadline = time.Time{}
		}
		c.pauseConversationLocked(convID, dec.Reason, now)
	case BehaviorWarn:
		if c.alertPrefs.MuteBehaviorAlerts {
			c.appendLogLocked(now, "INFO", fmt.Sprintf("MUTED behavior_warn conv_id=%q metric=%s reason=%q", convID, dec.Metric, dec.Reason))
		} else {
			c.notifyToastLocked(now, ToastLevelWarn, "Watchdog 行为护栏预警", fmt.Sprintf("%s\n%s", c.formatConvLabelLocked(convID), dec.Reason))
		}
	}
}

func (c *Coordinator) pauseConversationLocked(convID, reason string, now time.Time) {
	label := c.formatConvLabelLocked(convID)
	menuLabel := c.formatConvMenuLabelLocked(convID)
	c.paused[convID] = state.PausedConversation{
		Reason:   reason,
		PausedAt: now.UTC().Format(time.RFC3339),
		Label:    menuLabel,
	}
	c.saveStateLocked(now)
	c.appendLogLocked(now, "WARN", fmt.Sprintf("PAUSED conversation %q (%s): %s", convID, menuLabel, reason))
	c.notifyToastLocked(now, ToastLevelWarn, "Watchdog 单任务保护暂停", fmt.Sprintf("%s 已暂停：%s", label, reason))
}

func (c *Coordinator) tickProcNetLocked(now time.Time) {
	wfpActive := c.wfp.Active()
	hasInFlight := len(c.inFlight) > 0
	if !hasInFlight && !wfpActive {
		return
	}

	if c.lastProcNetAt.IsZero() || now.Sub(c.lastProcNetAt) >= procnetCheckInterval {
		c.lastProcNetAt = now
		procs, err := c.procNet.FindLanguageServer(c.cfg.AntigravityServerExeName)
		if err == nil && len(procs) > 0 {
			exePath := procs[0].ExePath
			c.lastServerExePath = exePath
			pids := matchingPIDs(procs, exePath)

			if wfpActive && (!strings.EqualFold(exePath, c.boundExePath) || !equalUint32Slices(pids, c.boundPIDs)) {
				if killed, rebindErr := c.wfp.RebindPIDs(exePath, pids); rebindErr != nil {
					c.appendLogLocked(now, "ERROR", fmt.Sprintf("WFP RebindPIDs failed: %v", rebindErr))
				} else {
					c.boundExePath = exePath
					c.boundPIDs = pids
					c.appendLogLocked(now, "AUDIT", fmt.Sprintf("WFP rebound exe=%q pids=%v killed_tcp=%d", exePath, pids, killed))
				}
			}

			if hasInFlight {
				var entries443 []procnet.TCPEntry
				for _, p := range procs {
					entries, listErr := c.procNet.ListNonLoopbackTCP4(p.PID)
					if listErr != nil {
						continue
					}
					for _, e := range entries {
						if e.RemotePort == 443 {
							entries443 = append(entries443, e)
						}
					}
				}
				c.lastChurnCount = c.churnTracker.Observe(entries443, now)
			}
		}
	}

	if !hasInFlight || c.breaker.State() == state.StateTripped {
		return
	}

	stallSec := c.cfg.NetworkBreaker.InFlightStallSec
	if stallSec <= 0 {
		return
	}
	stallDur := time.Duration(stallSec) * time.Second

	silentConvID := ""
	var maxSilent time.Duration
	var stalledEntries []*inFlightEntry
	ids := make([]string, 0, len(c.inFlight))
	for convID := range c.inFlight {
		ids = append(ids, convID)
	}
	sort.Strings(ids)
	for _, convID := range ids {
		entry := c.inFlight[convID]
		silence := now.Sub(entry.lastActivityAt)
		if silence > stallDur {
			stalledEntries = append(stalledEntries, entry)
			if !entry.stallFaultEmitted && silence > maxSilent {
				maxSilent = silence
				silentConvID = convID
			}
		}
	}
	if silentConvID == "" {
		return
	}

	probeFailing := !c.lastProbeOutcome.Reachable && c.lastProbeOutcome.ConsecutiveFails > 0
	churnThresh := c.cfg.NetworkBreaker.SocketChurnThreshold
	churnExceeded := churnThresh > 0 && c.lastChurnCount >= churnThresh
	if !probeFailing && !churnExceeded {
		return
	}

	for _, entry := range stalledEntries {
		entry.stallFaultEmitted = true
	}
	msg := fmt.Sprintf("in-flight conversation %s silent for %.0fs (probe_failing=%v, tcp443_churn=%d)",
		silentConvID, maxSilent.Seconds(), probeFailing, c.lastChurnCount)
	tr := c.breaker.OnFault(FaultSignal{
		Source:  ChannelProcNet,
		Kind:    FaultNetwork,
		ConvID:  silentConvID,
		Message: msg,
		At:      now,
	})
	c.handleBreakerTransitionLocked(tr, now)
}

func (c *Coordinator) trayWakeGraceDuration() time.Duration {
	activeInterval := time.Duration(c.cfg.Probe.ActiveIntervalSec) * time.Second
	if activeInterval <= 0 {
		activeInterval = defaultProbeActiveInterval
	}
	timeout := time.Duration(c.cfg.Probe.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	grace := 4*time.Second + activeInterval
	if minWithTimeout := 4*time.Second + timeout; minWithTimeout > grace {
		grace = minWithTimeout
	}
	if grace < 10*time.Second {
		grace = 10 * time.Second
	}
	return grace
}

func (c *Coordinator) prepareFallbackProbeLocked(now time.Time) (ProbeRunner, time.Duration, uint64, bool) {
	if c.probeRunner == nil || c.probeInFlight || c.breaker.State() == state.StateTripped {
		return nil, 0, 0, false
	}

	activeInterval := time.Duration(c.cfg.Probe.ActiveIntervalSec) * time.Second
	if activeInterval <= 0 {
		activeInterval = defaultProbeActiveInterval
	}
	idleInterval := time.Duration(c.cfg.Probe.IdleIntervalSec) * time.Second
	if idleInterval <= 0 {
		idleInterval = defaultProbeIdleInterval
	}

	activeStaleThreshold := 2 * activeInterval
	if activeStaleThreshold < minTrayStaleThreshold {
		activeStaleThreshold = minTrayStaleThreshold
	}
	idleStaleThreshold := idleInterval + activeInterval
	if idleStaleThreshold < activeStaleThreshold {
		idleStaleThreshold = activeStaleThreshold
	}

	isActive := len(c.inFlight) > 0 ||
		c.breaker.State() == state.StateDegraded ||
		(!c.lastActivityAt.IsZero() && now.Sub(c.lastActivityAt) <= activeCoolDownWindow)

	trayStale := false
	if c.lastTrayProbeAt.IsZero() {
		trayStale = true
	} else if !c.inFlightWakeGraceDeadline.IsZero() && now.Before(c.inFlightWakeGraceDeadline) {
		trayStale = false
	} else {
		staleThreshold := idleStaleThreshold
		if c.lastTrayProbeWasActive || len(c.inFlight) > 0 || c.breaker.State() == state.StateDegraded {
			staleThreshold = activeStaleThreshold
		}
		trayStale = now.Sub(c.lastTrayProbeAt) > staleThreshold
	}
	if !trayStale {
		return nil, 0, 0, false
	}

	interval := idleInterval
	if isActive {
		interval = activeInterval
	}
	if !c.lastProbeAt.IsZero() && now.Sub(c.lastProbeAt) < interval {
		return nil, 0, 0, false
	}

	timeout := time.Duration(c.cfg.Probe.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}

	c.probeInFlight = true
	c.lastProbeAt = now
	return c.probeRunner, timeout, c.probeGen, true
}

func (c *Coordinator) handleBreakerTransitionLocked(tr BreakerTransition, now time.Time) {
	if tr.Changed {
		switch tr.To {
		case state.StateTripped:
			c.onTrippedLocked(tr, now)
		case state.StateDegraded:
			if !c.lastTrayProbeAt.IsZero() && !c.lastTrayProbeWasActive && c.inFlightWakeGraceDeadline.IsZero() {
				c.inFlightWakeGraceDeadline = now.Add(c.trayWakeGraceDuration())
			}
			c.saveStateLocked(now)
			c.appendLogLocked(now, "WARN", fmt.Sprintf("DEGRADED: %s", tr.Reason))
			c.notifyToastLocked(now, ToastLevelWarn, "Watchdog 网络波动预警", fmt.Sprintf("检测到网络异常，进入观察期：%s", tr.Reason))
		case state.StateNormal:
			c.probeFailCount = 0
			c.probeErrors = nil
			c.resetStallFaultFlagsLocked()
			c.saveStateLocked(now)
			c.appendLogLocked(now, "INFO", "HEALED back to NORMAL")
			c.notifyToastLocked(now, ToastLevelInfo, "Watchdog 网络恢复", "网络观察期结束，已自动恢复 NORMAL 状态")
		}
		return
	}

	if tr.To == state.StateDegraded && !tr.Coalesced {
		c.saveStateLocked(now)
	}
}

func (c *Coordinator) resetStallFaultFlagsLocked() {
	for _, entry := range c.inFlight {
		entry.stallFaultEmitted = false
	}
}

func (c *Coordinator) onTrippedLocked(tr BreakerTransition, now time.Time) {
	c.inFlightWakeGraceDeadline = time.Time{}
	c.saveStateLocked(now)

	inc := c.buildIncidentLocked(tr, now)
	if path, err := state.WriteIncident(c.incidentsDir, inc); err != nil {
		c.appendLogLocked(now, "ERROR", fmt.Sprintf("write incident failed: %v", err))
	} else {
		c.lastIncidentPath = path
		c.lastIncident = &inc
	}

	c.appendLogLocked(now, "ERROR", fmt.Sprintf("TRIPPED id=%s category=%s reason=%q", tr.TripID, tr.Category, tr.Reason))
	c.notifyToastLocked(
		now,
		ToastLevelCritical,
		fmt.Sprintf("Watchdog 已全局熔断 [%s]", tr.Category),
		fmt.Sprintf("Trip ID: %s | 原因：%s", tr.TripID, tr.Reason),
	)

	delay := time.Duration(c.cfg.NetworkBreaker.WFPEscalationDelaySec) * time.Second
	if tr.Category == CategoryManualEmergency || (delay <= 0 && len(c.inFlight) > 0) {
		c.pendingStage2 = false
		c.stage2Deadline = time.Time{}
		if killed, err := c.engageWFPLocked(now); err == nil {
			c.saveStateLocked(now)
			c.updateIncidentActionsLocked(true, killed)
		}
		return
	}

	if len(c.inFlight) > 0 {
		c.pendingStage2 = true
		c.stage2Deadline = now.Add(delay)
	}
}

func (c *Coordinator) engageWFPLocked(now time.Time) (int, error) {
	procs, err := c.procNet.FindLanguageServer(c.cfg.AntigravityServerExeName)
	var exePath string
	var pids []uint32
	if err == nil && len(procs) > 0 {
		exePath = procs[0].ExePath
		c.lastServerExePath = exePath
		pids = matchingPIDs(procs, exePath)
	} else if c.lastServerExePath != "" {
		exePath = c.lastServerExePath
	}

	if exePath == "" {
		if err != nil {
			c.appendLogLocked(now, "WARN", fmt.Sprintf("stage2 WFP engage skipped: FindLanguageServer error: %v", err))
			return 0, err
		}
		c.appendLogLocked(now, "WARN", "stage2 WFP engage skipped: no validated language_server.exe process found")
		return 0, errors.New("no validated language_server.exe process found")
	}

	killed, engageErr := c.wfp.Engage(exePath, pids)
	if engageErr != nil {
		c.appendLogLocked(now, "ERROR", fmt.Sprintf("stage2 WFP engage failed for %q: %v", exePath, engageErr))
		return 0, engageErr
	}

	c.boundExePath = exePath
	c.boundPIDs = pids
	c.appendLogLocked(now, "AUDIT", fmt.Sprintf("stage2 WFP engaged exe=%q pids=%v killed_tcp=%d", exePath, pids, killed))
	return killed, nil
}

func (c *Coordinator) buildIncidentLocked(tr BreakerTransition, now time.Time) state.Incident {
	trippedAt := tr.TrippedAt
	if trippedAt.IsZero() {
		trippedAt = now
	}
	startedAt := tr.StartedAt
	if startedAt.IsZero() {
		startedAt = trippedAt
	}
	dur := trippedAt.Sub(startedAt).Seconds()
	if dur < 0 {
		dur = 0
	}

	var maxSilentSec float64
	affectedMap := make(map[string]state.AffectedConversation)
	for convID, inf := range c.inFlight {
		if s := now.Sub(inf.lastActivityAt).Seconds(); s > maxSilentSec {
			maxSilentSec = s
		}
		tp := inf.transcriptPath
		if tp == "" {
			tp = c.convTranscriptPath[convID]
		}
		affectedMap[convID] = state.AffectedConversation{
			ConversationID: convID,
			LastStepIndex:  c.lastStepIndex[convID],
			TranscriptPath: tp,
		}
	}
	for _, f := range tr.Faults {
		if f.ConversationID == "" {
			continue
		}
		if _, exists := affectedMap[f.ConversationID]; !exists {
			affectedMap[f.ConversationID] = state.AffectedConversation{
				ConversationID: f.ConversationID,
				LastStepIndex:  c.lastStepIndex[f.ConversationID],
				TranscriptPath: c.convTranscriptPath[f.ConversationID],
			}
		}
	}

	affectedIDs := make([]string, 0, len(affectedMap))
	for convID := range affectedMap {
		affectedIDs = append(affectedIDs, convID)
	}
	sort.Strings(affectedIDs)
	affected := make([]state.AffectedConversation, 0, len(affectedIDs))
	for _, convID := range affectedIDs {
		affected = append(affected, affectedMap[convID])
	}

	faults := make([]state.FaultRecord, len(tr.Faults))
	copy(faults, tr.Faults)
	probeErrs := make([]string, len(c.probeErrors))
	copy(probeErrs, c.probeErrors)

	probeFails := c.probeFailCount
	if c.lastProbeOutcome.ConsecutiveFails > probeFails {
		probeFails = c.lastProbeOutcome.ConsecutiveFails
	}

	return state.Incident{
		TripID:        tr.TripID,
		StartedAt:     startedAt.UTC().Format(time.RFC3339),
		TrippedAt:     trippedAt.UTC().Format(time.RFC3339),
		DurationSec:   dur,
		Category:      tr.Category,
		TriggerReason: fmt.Sprintf("触发全局熔断 [%s]：%s", tr.Category, tr.Reason),
		Evidence: state.IncidentEvidence{
			Faults:            faults,
			ProbeFailCount:    probeFails,
			ProbeErrors:       probeErrs,
			InFlightSilentSec: maxSilentSec,
			SocketChurnCount:  c.lastChurnCount,
		},
		AffectedConversations: affected,
		ActionsTaken: state.IncidentActions{
			Stage1HookLatched: true,
			Stage2WFPEnabled:  c.wfp.Active(),
		},
	}
}

func (c *Coordinator) updateIncidentActionsLocked(wfpEnabled bool, killedTCP int) {
	if c.lastIncident == nil {
		if c.lastIncidentPath == "" {
			c.lastIncidentPath = findIncidentPath(c.incidentsDir, c.breaker.Snapshot().TripID)
		}
		if c.lastIncidentPath != "" {
			if loaded, err := state.LoadIncident(c.lastIncidentPath); err == nil {
				c.lastIncident = &loaded
			}
		}
	}
	if c.lastIncident == nil {
		return
	}
	updated := *c.lastIncident
	updated.ActionsTaken.Stage1HookLatched = true
	updated.ActionsTaken.Stage2WFPEnabled = wfpEnabled
	updated.ActionsTaken.DisconnectedTCPCount = killedTCP
	if c.lastIncidentPath != "" {
		if err := state.SaveIncidentAtomic(c.lastIncidentPath, updated); err == nil {
			c.lastIncident = &updated
		}
		return
	}
	if path, err := state.WriteIncident(c.incidentsDir, updated); err == nil {
		c.lastIncidentPath = path
		c.lastIncident = &updated
	}
}

// StateSnapshot returns a thread-safe snapshot of the current watchdog state.
func (c *Coordinator) StateSnapshot() state.State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buildStateLocked(normalizeTime(c.nowFn()))
}

// LastProbeOutcome returns the latest upstream probe observation recorded by Coordinator.
func (c *Coordinator) LastProbeOutcome() probe.Outcome {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastProbeOutcome
}

// Close disengages any active dynamic WFP gate during clean shutdown.
func (c *Coordinator) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wfp.Disengage()
}

func (c *Coordinator) buildStateLocked(now time.Time) state.State {
	snap := c.breaker.Snapshot()

	inFlight := make(map[string]state.InFlightConversation, len(c.inFlight))
	for convID, inf := range c.inFlight {
		inFlight[convID] = state.InFlightConversation{
			StartedAt:      inf.startedAt.UTC().Format(time.RFC3339),
			TranscriptPath: inf.transcriptPath,
			Label:          c.formatConvMenuLabelLocked(convID),
		}
	}

	paused := make(map[string]state.PausedConversation, len(c.paused))
	for convID, p := range c.paused {
		if strings.TrimSpace(p.Label) == "" {
			if lbl := c.formatConvMenuLabelLocked(convID); lbl != "" && lbl != shortConvID(convID) {
				p.Label = lbl
			}
		}
		paused[convID] = p
	}

	faults := make([]state.FaultRecord, len(snap.RecentFaults))
	copy(faults, snap.RecentFaults)

	trippedAt := ""
	if !snap.TrippedAt.IsZero() {
		trippedAt = snap.TrippedAt.UTC().Format(time.RFC3339)
	}

	return state.State{
		SchemaVersion:         state.CurrentSchemaVersion,
		GlobalState:           snap.State,
		WFPGateActive:         c.wfp.Active(),
		TripID:                snap.TripID,
		TripCategory:          snap.TripCategory,
		TripReason:            snap.TripReason,
		TrippedAt:             trippedAt,
		InFlightConversations: inFlight,
		PausedConversations:   paused,
		ConversationOverrides: c.behavior.Overrides(),
		BehaviorGuardActive:   c.behavior.Enabled(),
		AlertPreferences:      cloneAlertPrefs(c.alertPrefs),
		LastToolAlert:         cloneToolAlert(c.lastToolAlert),
		RecentFaults:          faults,
		UpdatedAt:             now.UTC().Format(time.RFC3339),
	}
}

func (c *Coordinator) saveStateLocked(now time.Time) {
	st := c.buildStateLocked(now)
	if err := state.SaveAtomic(c.statePath, st); err != nil {
		c.appendLogLocked(now, "ERROR", fmt.Sprintf("save state.json failed: %v", err))
	}
}

func (c *Coordinator) pausedTerminateReply(reason string) ipc.Reply {
	return ipc.Reply{
		OK:          true,
		Decision:    ipc.DecisionTerminate,
		Reason:      reason,
		UserMessage: fmt.Sprintf("[Watchdog 单任务保护暂停] 原因：%s。该会话已暂停，请在系统托盘确认后解除暂停或追加预算。", reason),
	}
}

func (c *Coordinator) notifyToastLocked(now time.Time, level, title, body string) {
	c.notifyAlertLocked(now, ipc.ToastAlert{
		Level: level,
		Title: title,
		Body:  body,
	})
}

func (c *Coordinator) notifyAlertLocked(now time.Time, alert ipc.ToastAlert) {
	c.nextAlertID++
	alert.ID = c.nextAlertID
	alert.CreatedAt = normalizeTime(now).UTC().Format(time.RFC3339)
	if len(c.alertRing) >= maxAlertRingSize {
		c.alertRing = append(c.alertRing[:0], c.alertRing[1:]...)
	}
	c.alertRing = append(c.alertRing, alert)
	c.notifier.NotifyToast(alert.Level, alert.Title, alert.Body)
}

func (c *Coordinator) handleUpdateAlertPrefsLocked(upd *ipc.AlertPrefUpdate, now time.Time) ipc.Reply {
	if upd == nil {
		return ipc.Reply{OK: false, Error: "missing alert_pref payload"}
	}

	action := strings.TrimSpace(upd.Action)
	switch action {
	case "toggle_mute":
		c.alertPrefs.MuteBehaviorAlerts = !c.alertPrefs.MuteBehaviorAlerts
	case "set_mute":
		c.alertPrefs.MuteBehaviorAlerts = upd.Mute
	case "ignore_tool":
		tool := strings.TrimSpace(upd.ToolName)
		if tool == "" {
			return ipc.Reply{OK: false, Error: "tool_name must not be empty"}
		}
		if !containsIgnoreCase(c.alertPrefs.IgnoredTools, tool) {
			c.alertPrefs.IgnoredTools = append(c.alertPrefs.IgnoredTools, tool)
			sort.Slice(c.alertPrefs.IgnoredTools, func(i, j int) bool {
				return strings.ToLower(c.alertPrefs.IgnoredTools[i]) < strings.ToLower(c.alertPrefs.IgnoredTools[j])
			})
		}
	case "unignore_tool":
		tool := strings.TrimSpace(upd.ToolName)
		if tool == "" {
			return ipc.Reply{OK: false, Error: "tool_name must not be empty"}
		}
		filtered := c.alertPrefs.IgnoredTools[:0]
		for _, item := range c.alertPrefs.IgnoredTools {
			if !strings.EqualFold(strings.TrimSpace(item), tool) {
				filtered = append(filtered, item)
			}
		}
		if len(filtered) == 0 {
			c.alertPrefs.IgnoredTools = nil
		} else {
			c.alertPrefs.IgnoredTools = filtered
		}
	case "ignore_conv":
		convID := strings.TrimSpace(upd.ConversationID)
		if convID == "" {
			return ipc.Reply{OK: false, Error: "conversation_id must not be empty"}
		}
		if c.alertPrefs.IgnoredConversations == nil {
			c.alertPrefs.IgnoredConversations = make(map[string]string)
		}
		label := strings.TrimSpace(upd.Label)
		if label == "" {
			label = c.formatConvMenuLabelLocked(convID)
		}
		c.alertPrefs.IgnoredConversations[convID] = label
	case "unignore_conv":
		convID := strings.TrimSpace(upd.ConversationID)
		if convID == "" {
			return ipc.Reply{OK: false, Error: "conversation_id must not be empty"}
		}
		delete(c.alertPrefs.IgnoredConversations, convID)
		if len(c.alertPrefs.IgnoredConversations) == 0 {
			c.alertPrefs.IgnoredConversations = nil
		}
	case "toggle_behavior_guard":
		next := !c.behavior.Enabled()
		c.alertPrefs.BehaviorGuardEnabled = &next
		c.applyBehaviorGuardEnabledLocked(next, now)
	case "set_behavior_guard":
		next := upd.Enabled
		c.alertPrefs.BehaviorGuardEnabled = &next
		c.applyBehaviorGuardEnabledLocked(next, now)
	case "clear_all":
		c.alertPrefs.MuteBehaviorAlerts = false
		c.alertPrefs.IgnoredTools = nil
		c.alertPrefs.IgnoredConversations = nil
	default:
		return ipc.Reply{OK: false, Error: fmt.Sprintf("unsupported alert_pref action %q", upd.Action)}
	}

	c.behavior.SetRuntimeIgnores(c.alertPrefs.IgnoredTools, c.alertPrefs.IgnoredConversations)
	c.saveStateLocked(now)
	c.appendLogLocked(now, "AUDIT", fmt.Sprintf(
		"ALERT_PREFS action=%q behavior_guard=%v mute=%v ignored_tools=%d ignored_convs=%d",
		action, c.behavior.Enabled(), c.alertPrefs.MuteBehaviorAlerts, len(c.alertPrefs.IgnoredTools), len(c.alertPrefs.IgnoredConversations),
	))

	st := c.buildStateLocked(now)
	return ipc.Reply{OK: true, State: &st}
}

func (c *Coordinator) effectiveBehaviorGuardEnabledLocked() bool {
	if c.alertPrefs.BehaviorGuardEnabled != nil {
		return *c.alertPrefs.BehaviorGuardEnabled
	}
	return c.cfg.BehaviorGuard.Enabled
}

func (c *Coordinator) applyBehaviorGuardEnabledLocked(enabled bool, now time.Time) {
	c.behavior.SetEnabled(enabled)
	if !enabled {
		pausedIDs := make([]string, 0, len(c.paused))
		for convID := range c.paused {
			pausedIDs = append(pausedIDs, convID)
		}
		sort.Strings(pausedIDs)
		for _, convID := range pausedIDs {
			c.behavior.ResumeConversation(convID, false, now)
		}
		clear(c.paused)
		clear(c.notifiedPause)
		c.notifyToastLocked(
			now,
			ToastLevelInfo,
			"Watchdog 单任务保护已关闭",
			"已关闭轮次/时长/Token/重复工具掐断（仅保留断网与 401/403/429 熔断），原暂停会话已放行",
		)
		return
	}
	c.notifyToastLocked(
		now,
		ToastLevelInfo,
		"Watchdog 单任务保护已开启",
		"已开启单会话轮次/时长/Token/重复工具保护",
	)
}

func (c *Coordinator) shouldSuppressTripInjectLocked(convID, tripID string) bool {
	if convID == "" {
		return false
	}
	key := nonEmptyOrDefault(tripID, "tripped")
	if c.notifiedTrip[convID] == key {
		return true
	}
	c.notifiedTrip[convID] = key
	return false
}

func (c *Coordinator) shouldSuppressPauseInjectLocked(convID, pausedAt string) bool {
	if convID == "" {
		return false
	}
	key := nonEmptyOrDefault(pausedAt, "paused")
	if c.notifiedPause[convID] == key {
		return true
	}
	c.notifiedPause[convID] = key
	return false
}

func (c *Coordinator) recordConvMetaLocked(convID string, h *ipc.HookPayload) {
	if convID == "" || h == nil {
		return
	}
	meta := c.convMeta[convID]
	var ws string
	for _, p := range h.WorkspacePaths {
		if ws = workspaceBaseName(p); ws != "" {
			break
		}
	}
	if ws == "" {
		ws = workspaceBaseName(h.Cwd)
	}
	if ws != "" {
		meta.Workspace = ws
	}
	if inp := sanitizeSnippet(h.LastUserInput, 28); inp != "" {
		meta.LastUserInput = inp
	}
	if meta.Workspace != "" || meta.LastUserInput != "" {
		c.convMeta[convID] = meta
	}
}

func (c *Coordinator) formatConvLabelLocked(convID string) string {
	shortID := shortConvID(convID)
	meta := c.convMeta[convID]
	ws := strings.TrimSpace(meta.Workspace)
	inp := strings.TrimSpace(meta.LastUserInput)
	switch {
	case ws != "" && inp != "":
		return fmt.Sprintf("项目：%s｜对话：「%s」(#%s)", ws, truncateRunesStr(inp, 20), shortID)
	case ws != "":
		return fmt.Sprintf("项目：%s (#%s)", ws, shortID)
	case inp != "":
		return fmt.Sprintf("对话：「%s」(#%s)", truncateRunesStr(inp, 24), shortID)
	default:
		return fmt.Sprintf("会话 #%s", shortID)
	}
}

func (c *Coordinator) formatConvMenuLabelLocked(convID string) string {
	shortID := shortConvID(convID)
	meta := c.convMeta[convID]
	ws := strings.TrimSpace(meta.Workspace)
	inp := strings.TrimSpace(meta.LastUserInput)
	switch {
	case ws != "" && inp != "":
		return fmt.Sprintf("[%s] %s (#%s)", ws, truncateRunesStr(inp, 16), shortID)
	case ws != "":
		return fmt.Sprintf("[%s] (#%s)", ws, shortID)
	case inp != "":
		return fmt.Sprintf("%s (#%s)", truncateRunesStr(inp, 22), shortID)
	default:
		return shortID
	}
}

func shortConvID(convID string) string {
	trimmed := strings.TrimSpace(convID)
	runes := []rune(trimmed)
	if len(runes) <= 8 {
		return trimmed
	}
	return string(runes[:8])
}

func workspaceBaseName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	trimmed = strings.TrimRight(trimmed, `/\`)
	if trimmed == "" || (len(trimmed) == 2 && trimmed[1] == ':') {
		return ""
	}
	idx := strings.LastIndexAny(trimmed, `/\`)
	base := trimmed
	if idx >= 0 {
		base = trimmed[idx+1:]
	}
	base = strings.TrimSpace(base)
	if len(base) == 2 && base[1] == ':' {
		return ""
	}
	return base
}

func sanitizeSnippet(raw string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if collapsed == "" {
		return ""
	}
	return truncateRunesStr(collapsed, maxRunes)
}

func truncateRunesStr(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func containsIgnoreCase(items []string, target string) bool {
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}

func cloneAlertPrefs(src state.AlertPreferences) state.AlertPreferences {
	out := state.AlertPreferences{
		MuteBehaviorAlerts: src.MuteBehaviorAlerts,
	}
	if src.BehaviorGuardEnabled != nil {
		v := *src.BehaviorGuardEnabled
		out.BehaviorGuardEnabled = &v
	}
	if len(src.IgnoredTools) > 0 {
		out.IgnoredTools = append([]string(nil), src.IgnoredTools...)
	}
	if len(src.IgnoredConversations) > 0 {
		out.IgnoredConversations = make(map[string]string, len(src.IgnoredConversations))
		for k, v := range src.IgnoredConversations {
			out.IgnoredConversations[k] = v
		}
	}
	return out
}

func cloneToolAlert(src *state.ToolAlertSummary) *state.ToolAlertSummary {
	if src == nil {
		return nil
	}
	cp := *src
	return &cp
}

func (c *Coordinator) alertsSinceLocked(sinceID uint64) []ipc.ToastAlert {
	if sinceID >= c.nextAlertID || len(c.alertRing) == 0 {
		return nil
	}
	var out []ipc.ToastAlert
	for _, a := range c.alertRing {
		if a.ID > sinceID {
			out = append(out, a)
		}
	}
	return out
}

func (c *Coordinator) appendLogLocked(now time.Time, level, msg string) {
	if c.logPath == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.logPath), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(c.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	line := fmt.Sprintf("%s [%s] %s\n", now.UTC().Format(time.RFC3339), level, msg)
	_, _ = f.WriteString(line)
}

func matchingPIDs(procs []procnet.ServerProcess, exePath string) []uint32 {
	var pids []uint32
	for _, p := range procs {
		if strings.EqualFold(p.ExePath, exePath) && p.PID != 0 {
			pids = append(pids, p.PID)
		}
	}
	return sortedUniquePIDs(pids)
}

func sortedUniquePIDs(pids []uint32) []uint32 {
	if len(pids) == 0 {
		return nil
	}
	seen := make(map[uint32]struct{}, len(pids))
	out := make([]uint32, 0, len(pids))
	for _, pid := range pids {
		if pid == 0 {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		out = append(out, pid)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func equalUint32Slices(a, b []uint32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func formatHookError(errVal any) string {
	switch v := errVal.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	default:
		s := strings.TrimSpace(fmt.Sprintf("%v", v))
		if s == "" || s == "<nil>" || s == "map[]" {
			return ""
		}
		return s
	}
}

func findIncidentPath(incidentsDir, tripID string) string {
	if incidentsDir == "" || tripID == "" {
		return ""
	}
	entries, err := os.ReadDir(incidentsDir)
	if err != nil {
		return ""
	}
	suffix := "_" + sanitizeFilenameToken(tripID) + ".json"
	var matches []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), suffix) {
			matches = append(matches, filepath.Join(incidentsDir, e.Name()))
		}
	}
	if len(matches) == 0 {
		return ""
	}
	sort.Strings(matches)
	return matches[len(matches)-1]
}

func sanitizeFilenameToken(s string) string {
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

func isFileNotExist(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, windows.ERROR_FILE_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_PATH_NOT_FOUND)
}
