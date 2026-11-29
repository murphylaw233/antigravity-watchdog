//go:build windows

package ui

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/engine"
	"github.com/murphylaw233/antigravity-watchdog/internal/ipc"
	"github.com/murphylaw233/antigravity-watchdog/internal/probe"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
	"github.com/murphylaw233/antigravity-watchdog/internal/transcript"
	"golang.org/x/sys/windows"
)

const (
	trayClassName = "AntigravityWatchdogTrayWindow"
	trayIconID    = 1

	trayStatusPollInterval  = 2 * time.Second
	trayTokenEstimatePeriod = 30 * time.Second
	trayActiveCooldown      = 60 * time.Second
	trayDefaultActiveProbe = 8 * time.Second
	trayDefaultIdleProbe   = 60 * time.Second
	trayDefaultProbeTO     = 6 * time.Second
	trayIPCCallTimeout     = 1500 * time.Millisecond
	trayStatusCallTimeout  = 400 * time.Millisecond

	cmdIDTrip             uint16 = 1001
	cmdIDUnlock           uint16 = 1002
	cmdIDOpenIncident     uint16 = 1003
	cmdIDOpenLogs         uint16 = 1004
	cmdIDOpenConfig       uint16 = 1005
	cmdIDExit             uint16 = 1006
	cmdIDToggleMute       uint16 = 1007
	cmdIDIgnoreLastTool   uint16 = 1008
	cmdIDIgnoreLastConv      uint16 = 1009
	cmdIDClearIgnores        uint16 = 1010
	cmdIDToggleBehaviorGuard uint16 = 1011
	cmdIDResumeBase          uint16 = 2000
	cmdIDUnignoreToolBase uint16 = 3000
	cmdIDUnignoreConvBase uint16 = 3500

	timerRefreshID uintptr = 1
	timerRefreshMs uint32  = 2000

	wmNull          = 0x0000
	wmDestroy       = 0x0002
	wmClose         = 0x0010
	wmTimer         = 0x0113
	wmUser          = 0x0400
	wmAppTray       = wmUser + 1
	wmAppNotify     = wmUser + 2
	wmAppRefresh    = wmUser + 3
	wmLButtonUp         = 0x0202
	wmLButtonDblClk     = 0x0203
	wmRButtonUp         = 0x0205
	wmContextMenu       = 0x007B
	ninBalloonUserClick = 0x0405

	nimAdd     = 0x00000000
	nimModify  = 0x00000001
	nimDelete  = 0x00000002
	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004
	nifInfo    = 0x00000010

	niifInfo    = 0x00000001
	niifWarning = 0x00000002
	niifError   = 0x00000003

	mfString    = 0x00000000
	mfGrayed    = 0x00000001
	mfDisabled  = 0x00000002
	mfChecked   = 0x00000008
	mfPopup     = 0x00000010
	mfSeparator = 0x00000800

	tpmRightAlign  = 0x0008
	tpmBottomAlign = 0x0020
	tpmNonotify    = 0x0080
	tpmReturnCmd   = 0x0100

	mbYesNo         = 0x00000004
	mbIconError     = 0x00000010
	mbIconWarning   = 0x00000030
	mbSetForeground = 0x00010000
	idYes           = 6

	dibRGBColors = 0
	biRGB        = 0
	swShowNormal = 1

	trayIconSize = 32
)

var (
	modKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	modUser32   = windows.NewLazySystemDLL("user32.dll")
	modGdi32    = windows.NewLazySystemDLL("gdi32.dll")
	modShell32  = windows.NewLazySystemDLL("shell32.dll")

	procGetModuleHandleW      = modKernel32.NewProc("GetModuleHandleW")
	procGetConsoleProcessList = modKernel32.NewProc("GetConsoleProcessList")
	procFreeConsole           = modKernel32.NewProc("FreeConsole")

	procRegisterClassExW       = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW        = modUser32.NewProc("CreateWindowExW")
	procDestroyWindow          = modUser32.NewProc("DestroyWindow")
	procDefWindowProcW         = modUser32.NewProc("DefWindowProcW")
	procGetMessageW            = modUser32.NewProc("GetMessageW")
	procTranslateMessage       = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW       = modUser32.NewProc("DispatchMessageW")
	procPostMessageW           = modUser32.NewProc("PostMessageW")
	procPostQuitMessage        = modUser32.NewProc("PostQuitMessage")
	procSetTimer               = modUser32.NewProc("SetTimer")
	procKillTimer              = modUser32.NewProc("KillTimer")
	procGetCursorPos           = modUser32.NewProc("GetCursorPos")
	procSetForegroundWindow    = modUser32.NewProc("SetForegroundWindow")
	procCreatePopupMenu        = modUser32.NewProc("CreatePopupMenu")
	procDestroyMenu            = modUser32.NewProc("DestroyMenu")
	procAppendMenuW            = modUser32.NewProc("AppendMenuW")
	procTrackPopupMenu         = modUser32.NewProc("TrackPopupMenu")
	procMessageBoxW            = modUser32.NewProc("MessageBoxW")
	procCreateIconIndirect     = modUser32.NewProc("CreateIconIndirect")
	procDestroyIcon            = modUser32.NewProc("DestroyIcon")
	procRegisterWindowMessageW = modUser32.NewProc("RegisterWindowMessageW")

	procCreateDIBSection = modGdi32.NewProc("CreateDIBSection")
	procCreateBitmap     = modGdi32.NewProc("CreateBitmap")
	procDeleteObject     = modGdi32.NewProc("DeleteObject")

	procShellNotifyIconW = modShell32.NewProc("Shell_NotifyIconW")
	procShellExecuteW    = modShell32.NewProc("ShellExecuteW")
)

type winPoint struct {
	X int32
	Y int32
}

type winMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      winPoint
}

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type bitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type bitmapInfo struct {
	BmiHeader bitmapInfoHeader
	BmiColors [1]uint32
}

type iconInfo struct {
	FIcon    int32
	XHotspot uint32
	YHotspot uint32
	HbmMask  uintptr
	HbmColor uintptr
}

type notifyIconDataW struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         windows.GUID
	HBalloonIcon     uintptr
}

// TrayMenuItemKind identifies the type of entry in a rendered TrayMenuModel.
type TrayMenuItemKind string

const (
	TrayItemInfo      TrayMenuItemKind = "info"
	TrayItemAction    TrayMenuItemKind = "action"
	TrayItemSeparator TrayMenuItemKind = "separator"
	TrayItemSubmenu   TrayMenuItemKind = "submenu"
)

// TrayPausedConversation describes one Domain C paused conversation entry in the tray submenu.
type TrayPausedConversation struct {
	ConversationID string
	Reason         string
	PausedAt       string
	CommandID      uint16
	Label          string
}

// TrayMenuItem models a single top-level or submenu item in the tray popup menu.
type TrayMenuItem struct {
	Kind           TrayMenuItemKind
	ID             uint16
	Text           string
	Enabled        bool
	Checked        bool
	ConversationID string
	Target         string
	Children       []TrayMenuItem
}

// TrayMenuModel captures the complete state-derived presentation of the system tray UI.
type TrayMenuModel struct {
	State               state.GlobalState
	IconColor           string
	Tooltip             string
	SummaryLine1        string
	SummaryLine2        string
	ProbeLine           string
	TodayTokens         int64
	TodayTokensLine     string
	PausedCount         int
	PausedConversations []TrayPausedConversation
	LatestIncident      string
	Items               []TrayMenuItem
}

// BuildTrayMenuModel builds the deterministic Spec 8.4 tray icon/tooltip/menu model from state and probe data.
func BuildTrayMenuModel(
	st state.State,
	probeOK, probeKnown bool,
	lastProbeSuccess time.Time,
	latestIncident string,
	todayTokens int64,
) TrayMenuModel {
	if !st.GlobalState.Valid() {
		st.GlobalState = state.StateNormal
	}

	var iconColor string
	var stateSummary string
	var inFlightSummary string

	switch st.GlobalState {
	case state.StateTripped:
		iconColor = "red"
		stateSummary = formatTrippedSummary(st.TripCategory, st.TripReason)
		inFlightSummary = "已锁定全部会话"
	case state.StateDegraded:
		iconColor = "yellow"
		stateSummary = "波动观察中"
		inFlightSummary = "观察中"
	default:
		iconColor = "green"
		stateSummary = "正常"
		inFlightSummary = "未触发"
	}

	wfpSummary := "关闭"
	if st.WFPGateActive {
		wfpSummary = "开启"
	}

	probeState := "未知"
	if probeKnown {
		if probeOK {
			probeState = "可达"
		} else {
			probeState = "不可达"
		}
	}
	lastSuccessText := "无"
	if !lastProbeSuccess.IsZero() {
		lastSuccessText = lastProbeSuccess.Local().Format("15:04:05")
	}

	bgSummary := "关"
	if st.BehaviorGuardActive {
		bgSummary = "开"
	}

	summaryLine1 := "[●] Antigravity Watchdog — 状态: " + stateSummary
	summaryLine2 := fmt.Sprintf("在途拦截: %s | WFP 闸门: %s | 单任务保护: %s", inFlightSummary, wfpSummary, bgSummary)
	probeLine := fmt.Sprintf("网络探针: %s (上次成功: %s)", probeState, lastSuccessText)
	todayTokensLine := fmt.Sprintf("今日监控 Token: %s (只读估算)", formatTokenCount(todayTokens))

	pausedIDs := make([]string, 0, len(st.PausedConversations))
	for convID := range st.PausedConversations {
		pausedIDs = append(pausedIDs, convID)
	}
	sort.Strings(pausedIDs)

	pausedList := make([]TrayPausedConversation, 0, len(pausedIDs))
	pausedChildren := make([]TrayMenuItem, 0, len(pausedIDs))
	for i, convID := range pausedIDs {
		p := st.PausedConversations[convID]
		cmdID := uint16(int(cmdIDResumeBase) + i)
		label := formatPausedLabel(convID, p.Label, p.Reason)
		pausedList = append(pausedList, TrayPausedConversation{
			ConversationID: convID,
			Reason:         p.Reason,
			PausedAt:       p.PausedAt,
			CommandID:      cmdID,
			Label:          label,
		})
		pausedChildren = append(pausedChildren, TrayMenuItem{
			Kind:           TrayItemAction,
			ID:             cmdID,
			Text:           label,
			Enabled:        true,
			ConversationID: convID,
		})
	}

	alertPrefsItem := buildAlertPrefsSubmenu(st)
	cleanIncident := strings.TrimSpace(latestIncident)
	tooltip := buildTrayTooltip(st, probeState)

	bgToggleText := "[ ] 单任务行为保护：已关闭 (仅防断网/额度，点击开启)"
	if st.BehaviorGuardActive {
		bgToggleText = "[✓] 单任务行为保护：已开启 (点击关闭，仅留断网/额度熔断)"
	}

	items := []TrayMenuItem{
		{Kind: TrayItemInfo, Text: summaryLine1, Enabled: false},
		{Kind: TrayItemInfo, Text: summaryLine2, Enabled: false},
		{Kind: TrayItemSeparator},
		{Kind: TrayItemAction, ID: cmdIDTrip, Text: "[!] 紧急停止全部 Agent (立即软熔断 + WFP 断网)", Enabled: true},
		{Kind: TrayItemAction, ID: cmdIDUnlock, Text: "[✓] 手动解锁并恢复监控...", Enabled: true},
		{Kind: TrayItemAction, ID: cmdIDToggleBehaviorGuard, Text: bgToggleText, Enabled: true, Checked: st.BehaviorGuardActive},
		{
			Kind:     TrayItemSubmenu,
			Text:     fmt.Sprintf("[↺] 解除单会话暂停 (当前: %d 个)", len(pausedList)),
			Enabled:  len(pausedList) > 0,
			Children: pausedChildren,
		},
		alertPrefsItem,
		{Kind: TrayItemSeparator},
		{Kind: TrayItemInfo, Text: probeLine, Enabled: false},
		{Kind: TrayItemInfo, Text: todayTokensLine, Enabled: false},
		{Kind: TrayItemSeparator},
		{Kind: TrayItemAction, ID: cmdIDOpenIncident, Text: "[ ] 打开最近一次事故报告 (.json)", Enabled: cleanIncident != ""},
		{Kind: TrayItemAction, ID: cmdIDOpenLogs, Text: "[ ] 打开监控日志目录", Enabled: true},
		{Kind: TrayItemAction, ID: cmdIDOpenConfig, Text: "[ ] 打开配置文件 (config.json)", Enabled: true},
		{Kind: TrayItemSeparator},
		{Kind: TrayItemAction, ID: cmdIDExit, Text: "退出托盘", Enabled: true},
	}

	return TrayMenuModel{
		State:               st.GlobalState,
		IconColor:           iconColor,
		Tooltip:             tooltip,
		SummaryLine1:        summaryLine1,
		SummaryLine2:        summaryLine2,
		ProbeLine:           probeLine,
		TodayTokens:         todayTokens,
		TodayTokensLine:     todayTokensLine,
		PausedCount:         len(pausedList),
		PausedConversations: pausedList,
		LatestIncident:      cleanIncident,
		Items:               items,
	}
}

func formatTokenCount(tokens int64) string {
	switch {
	case tokens <= 0:
		return "0"
	case tokens < 1_000:
		return fmt.Sprintf("%d", tokens)
	case tokens < 1_000_000:
		return fmt.Sprintf("%.1fK", float64(tokens)/1_000.0)
	case tokens < 1_000_000_000:
		return fmt.Sprintf("%.1fM", float64(tokens)/1_000_000.0)
	default:
		return fmt.Sprintf("%.1fB", float64(tokens)/1_000_000_000.0)
	}
}

// EstimateTodayTokens performs a strictly read-only, shared-read scan across today's
// <geminiRoot>\antigravity\brain\*\*.system_generated\logs\transcript.jsonl files
// and sums TotalTokens() for KindSuccessTurn entries occurring on now's local date.
func EstimateTodayTokens(geminiRoot string, now time.Time) int64 {
	trimmedRoot := strings.TrimSpace(geminiRoot)
	if trimmedRoot == "" {
		return 0
	}

	brainRoot := filepath.Join(trimmedRoot, "antigravity", "brain")
	entries, err := os.ReadDir(brainRoot)
	if err != nil {
		return 0
	}

	loc := now.Location()
	if loc == nil {
		loc = time.Local
	}
	todayY, todayM, todayD := now.In(loc).Date()

	var total int64
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		convID := entry.Name()
		transcriptPath := filepath.Join(brainRoot, convID, ".system_generated", "logs", "transcript.jsonl")
		total += estimateFileTodayTokens(convID, transcriptPath, loc, todayY, todayM, todayD)
	}
	return total
}

func estimateFileTodayTokens(
	convID, path string,
	loc *time.Location,
	todayY int, todayM time.Month, todayD int,
) int64 {
	f, err := openFileSharedReadUI(path)
	if err != nil {
		return 0
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return 0
	}

	modY, modM, modD := info.ModTime().In(loc).Date()
	if modY != todayY || modM != todayM || modD != todayD {
		return 0
	}

	var sum int64
	reader := bufio.NewReaderSize(f, 32*1024)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				if ev, err := transcript.ClassifyLine(convID, trimmed); err == nil && ev.Kind == transcript.KindSuccessTurn {
					include := ev.CreatedAt.IsZero()
					if !include {
						evY, evM, evD := ev.CreatedAt.In(loc).Date()
						include = evY == todayY && evM == todayM && evD == todayD
					}
					if include {
						if tokens := ev.TotalTokens(); tokens > 0 {
							sum += tokens
						}
					}
				}
			}
		}
		if readErr != nil {
			if errorsIsEOF(readErr) {
				break
			}
			break
		}
	}
	return sum
}

func errorsIsEOF(err error) bool {
	return err == io.EOF
}

func openFileSharedReadUI(path string) (*os.File, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}

func formatTrippedSummary(category, reason string) string {
	cat := strings.TrimSpace(category)
	rsn := truncateRunes(strings.TrimSpace(reason), 48)
	switch {
	case cat != "" && rsn != "":
		return fmt.Sprintf("已熔断 (%s: %s)", cat, rsn)
	case cat != "":
		return fmt.Sprintf("已熔断 (%s)", cat)
	case rsn != "":
		return fmt.Sprintf("已熔断 (%s)", rsn)
	default:
		return "已熔断"
	}
}

func buildAlertPrefsSubmenu(st state.State) TrayMenuItem {
	prefs := st.AlertPreferences
	ignoredTools := make([]string, 0, len(prefs.IgnoredTools))
	for _, t := range prefs.IgnoredTools {
		if trimmed := strings.TrimSpace(t); trimmed != "" {
			ignoredTools = append(ignoredTools, trimmed)
		}
	}
	sort.Slice(ignoredTools, func(i, j int) bool {
		return strings.ToLower(ignoredTools[i]) < strings.ToLower(ignoredTools[j])
	})

	ignoredConvIDs := make([]string, 0, len(prefs.IgnoredConversations))
	for convID := range prefs.IgnoredConversations {
		ignoredConvIDs = append(ignoredConvIDs, convID)
	}
	sort.Strings(ignoredConvIDs)

	ignoreCount := len(ignoredTools) + len(ignoredConvIDs)
	subTitle := "[ ] 提示与忽略设置"
	switch {
	case prefs.MuteBehaviorAlerts && ignoreCount > 0:
		subTitle = fmt.Sprintf("[~] 提示与忽略设置 (已静音 · 已忽略 %d 项)", ignoreCount)
	case prefs.MuteBehaviorAlerts:
		subTitle = "[~] 提示与忽略设置 (已静音)"
	case ignoreCount > 0:
		subTitle = fmt.Sprintf("[~] 提示与忽略设置 (已忽略 %d 项)", ignoreCount)
	}

	children := []TrayMenuItem{
		{
			Kind:    TrayItemAction,
			ID:      cmdIDToggleMute,
			Text:    "静音行为提醒（忽略重复工具与预警弹窗，保留熔断与暂停）",
			Enabled: true,
			Checked: prefs.MuteBehaviorAlerts,
		},
	}

	if st.LastToolAlert != nil {
		toolName := strings.TrimSpace(st.LastToolAlert.ToolName)
		convID := strings.TrimSpace(st.LastToolAlert.ConversationID)
		showTool := toolName != "" && !containsStringFold(ignoredTools, toolName)
		_, convAlreadyIgnored := prefs.IgnoredConversations[convID]
		showConv := convID != "" && !convAlreadyIgnored

		if showTool || showConv {
			children = append(children, TrayMenuItem{Kind: TrayItemSeparator})
			if showTool {
				children = append(children, TrayMenuItem{
					Kind:    TrayItemAction,
					ID:      cmdIDIgnoreLastTool,
					Text:    fmt.Sprintf("忽略最近工具 %q（不再提示）", truncateRunes(toolName, 24)),
					Enabled: true,
					Target:  toolName,
				})
			}
			if showConv {
				convLabel := strings.TrimSpace(st.LastToolAlert.Label)
				if convLabel == "" {
					convLabel = truncateRunes(convID, 28)
				}
				children = append(children, TrayMenuItem{
					Kind:           TrayItemAction,
					ID:             cmdIDIgnoreLastConv,
					Text:           fmt.Sprintf("忽略最近对话 %s", truncateRunes(convLabel, 36)),
					Enabled:        true,
					ConversationID: convID,
					Target:         convLabel,
				})
			}
		}
	}

	if ignoreCount > 0 {
		children = append(children, TrayMenuItem{Kind: TrayItemSeparator})
		for i, toolName := range ignoredTools {
			children = append(children, TrayMenuItem{
				Kind:    TrayItemAction,
				ID:      uint16(int(cmdIDUnignoreToolBase) + i),
				Text:    fmt.Sprintf("恢复提示：工具 %q", truncateRunes(toolName, 24)),
				Enabled: true,
				Target:  toolName,
			})
		}
		for i, convID := range ignoredConvIDs {
			convLabel := strings.TrimSpace(prefs.IgnoredConversations[convID])
			if convLabel == "" {
				convLabel = truncateRunes(convID, 28)
			}
			children = append(children, TrayMenuItem{
				Kind:           TrayItemAction,
				ID:             uint16(int(cmdIDUnignoreConvBase) + i),
				Text:           fmt.Sprintf("恢复提示：对话 %s", truncateRunes(convLabel, 36)),
				Enabled:        true,
				ConversationID: convID,
				Target:         convLabel,
			})
		}
		children = append(children, TrayMenuItem{Kind: TrayItemSeparator})
		children = append(children, TrayMenuItem{
			Kind:    TrayItemAction,
			ID:      cmdIDClearIgnores,
			Text:    "清空全部忽略并恢复提示",
			Enabled: true,
		})
	}

	return TrayMenuItem{
		Kind:     TrayItemSubmenu,
		Text:     subTitle,
		Enabled:  true,
		Children: children,
	}
}

func containsStringFold(items []string, target string) bool {
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}

func formatPausedLabel(convID, convLabel, reason string) string {
	idLabel := strings.TrimSpace(convLabel)
	if idLabel == "" {
		idLabel = truncateRunes(strings.TrimSpace(convID), 28)
	} else {
		idLabel = truncateRunes(idLabel, 36)
	}
	rsn := truncateRunes(strings.TrimSpace(reason), 36)
	if rsn == "" {
		return idLabel
	}
	return fmt.Sprintf("%s (%s)", idLabel, rsn)
}

func buildTrayTooltip(st state.State, probeState string) string {
	var stateName string
	switch st.GlobalState {
	case state.StateTripped:
		stateName = "已熔断"
	case state.StateDegraded:
		stateName = "波动观察中"
	default:
		stateName = "正常"
	}
	wfpStr := "关"
	if st.WFPGateActive {
		wfpStr = "开"
	}
	tip := fmt.Sprintf(
		"Antigravity Watchdog — %s | 在途:%d 暂停:%d WFP:%s 探针:%s",
		stateName,
		len(st.InFlightConversations),
		len(st.PausedConversations),
		wfpStr,
		probeState,
	)
	return truncateUTF16Units(tip, 127)
}

func truncateRunes(s string, maxRunes int) string {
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

func truncateUTF16Units(s string, maxUnits int) string {
	if maxUnits <= 0 {
		return ""
	}
	var count int
	for idx, r := range s {
		n := 1
		if r > 0xFFFF {
			n = 2
		}
		if count+n > maxUnits {
			return s[:idx]
		}
		count += n
	}
	return s
}

// resolveMenuCommand maps a Win32 menu command ID back to its high-level action, conversation ID, and target.
func resolveMenuCommand(model TrayMenuModel, cmdID uint16) (action string, convID string, target string) {
	switch cmdID {
	case cmdIDTrip:
		return "trip", "", ""
	case cmdIDUnlock:
		return "unlock", "", ""
	case cmdIDOpenIncident:
		return "open_incident", "", ""
	case cmdIDOpenLogs:
		return "open_logs", "", ""
	case cmdIDOpenConfig:
		return "open_config", "", ""
	case cmdIDExit:
		return "exit", "", ""
	case cmdIDToggleMute:
		return "toggle_mute", "", ""
	case cmdIDClearIgnores:
		return "clear_ignores", "", ""
	case cmdIDToggleBehaviorGuard:
		return "toggle_behavior_guard", "", ""
	}
	for _, p := range model.PausedConversations {
		if p.CommandID == cmdID {
			return "resume_conversation", p.ConversationID, ""
		}
	}
	for _, item := range model.Items {
		if item.Kind != TrayItemSubmenu {
			continue
		}
		for _, child := range item.Children {
			if child.ID != cmdID {
				continue
			}
			switch {
			case cmdID == cmdIDIgnoreLastTool:
				return "ignore_last_tool", "", child.Target
			case cmdID == cmdIDIgnoreLastConv:
				return "ignore_last_conv", child.ConversationID, child.Target
			case cmdID >= cmdIDUnignoreToolBase && cmdID < cmdIDUnignoreConvBase:
				return "unignore_tool", "", child.Target
			case cmdID >= cmdIDUnignoreConvBase:
				return "unignore_conv", child.ConversationID, child.Target
			}
		}
	}
	return "", "", ""
}

// FindLatestIncidentFile returns the full path to the newest *.json file in incidentsDir, or "" if none exists.
func FindLatestIncidentFile(incidentsDir string) string {
	dir := strings.TrimSpace(incidentsDir)
	if dir == "" {
		return ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}

	var bestPath string
	var bestName string
	var bestMod time.Time
	hasBest := false

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.EqualFold(filepath.Ext(name), ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		mod := info.ModTime()
		if !hasBest || mod.After(bestMod) || (mod.Equal(bestMod) && name > bestName) {
			hasBest = true
			bestMod = mod
			bestName = name
			bestPath = filepath.Join(dir, name)
		}
	}
	return bestPath
}

type toastMessage struct {
	level     string
	title     string
	body      string
	metric    string
	convID    string
	convLabel string
	toolName  string
}

type trayToastSink struct {
	fallback engine.Notifier

	mu    sync.Mutex
	hwnd  uintptr
	queue []toastMessage
}

func newTrayToastSink(fallback engine.Notifier) *trayToastSink {
	return &trayToastSink{fallback: fallback}
}

func (s *trayToastSink) NotifyToast(level, title, body string) {
	s.NotifyAlert(toastMessage{
		level: level,
		title: title,
		body:  body,
	})
}

func (s *trayToastSink) NotifyAlert(msg toastMessage) {
	if s == nil {
		return
	}
	if s.fallback != nil {
		s.fallback.NotifyToast(msg.level, msg.title, msg.body)
	}

	s.mu.Lock()
	if len(s.queue) >= 32 {
		s.queue = append(s.queue[:0], s.queue[1:]...)
	}
	s.queue = append(s.queue, msg)
	hwnd := s.hwnd
	s.mu.Unlock()

	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(hwnd, wmAppNotify, 0, 0)
	}
}

func (s *trayToastSink) attachWindow(hwnd uintptr) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.hwnd = hwnd
	pending := len(s.queue) > 0
	s.mu.Unlock()

	if pending && hwnd != 0 {
		_, _, _ = procPostMessageW.Call(hwnd, wmAppNotify, 0, 0)
	}
}

func (s *trayToastSink) detachWindow() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.hwnd = 0
	s.mu.Unlock()
}

func (s *trayToastSink) drain() []toastMessage {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return nil
	}
	out := make([]toastMessage, len(s.queue))
	copy(out, s.queue)
	s.queue = s.queue[:0]
	return out
}

type trayOptions struct {
	cfg           config.Config
	dataDir       string
	pipeName      string
	directControl func(ipc.Message) ipc.Reply
	toastSink     *trayToastSink
	stopSignal    <-chan struct{}
}

// RunTray runs the user-session system tray UI and user-context upstream probe loop.
func RunTray(cfg config.Config) error {
	return RunTrayWithOptions(cfg, DefaultDataDir, ipc.PipeName)
}

// RunTrayWithOptions runs the system tray UI using custom dataDir and pipeName.
func RunTrayWithOptions(cfg config.Config, dataDir, pipeName string) error {
	detachStandaloneConsoleIfOwned()
	return runTrayWithOptions(trayOptions{
		cfg:      cfg,
		dataDir:  dataDir,
		pipeName: pipeName,
	})
}

func detachStandaloneConsoleIfOwned() {
	var pids [4]uint32
	ret, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	if ret == 1 {
		_, _, _ = procFreeConsole.Call()
	}
}

var (
	trayClassOnce     sync.Once
	trayClassErr      error
	trayWndProcPtr    = syscall.NewCallback(trayWndProc)
	activeTrays       sync.Map
	taskbarCreatedMsg uint32
)

func ensureTrayWindowClass(hInstance uintptr) error {
	trayClassOnce.Do(func() {
		msgName, err := windows.UTF16PtrFromString("TaskbarCreated")
		if err == nil {
			r, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(msgName)))
			taskbarCreatedMsg = uint32(r)
		}

		classPtr, err := windows.UTF16PtrFromString(trayClassName)
		if err != nil {
			trayClassErr = err
			return
		}
		wcx := wndClassExW{
			CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
			LpfnWndProc:   trayWndProcPtr,
			HInstance:     hInstance,
			LpszClassName: classPtr,
		}
		atom, _, callErr := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wcx)))
		if atom == 0 {
			trayClassErr = fmt.Errorf("RegisterClassExW: %w", callErr)
		}
	})
	return trayClassErr
}

type trayRuntime struct {
	opts       trayOptions
	hwnd       uintptr
	iconGreen  uintptr
	iconYellow uintptr
	iconRed    uintptr
	iconAdded  bool
	nowFn      func() time.Time
	probeFn    func(context.Context, []string, *url.URL, time.Duration) (bool, string)

	mu                sync.Mutex
	currentState      state.State
	probeOK           bool
	probeKnown        bool
	lastProbeSuccess  time.Time
	lastActivitySeen  time.Time
	todayTokens       int64
	lastTokenEstimate time.Time
	hasStatusInit     bool
	hasAlertCursor    bool
	lastSeenAlertID   uint64
	prevGlobalState   state.GlobalState
	prevTripID        string
	prevPausedIDs     map[string]struct{}
	lastShownToast    toastMessage

	toastSink   *trayToastSink
	probeWakeCh chan struct{}
	stopCh      chan struct{}
	stopOnce    sync.Once
	wg          sync.WaitGroup
}

func runTrayWithOptions(opts trayOptions) error {
	if strings.TrimSpace(opts.dataDir) == "" {
		opts.dataDir = DefaultDataDir
	}
	if strings.TrimSpace(opts.pipeName) == "" {
		opts.pipeName = ipc.PipeName
	}
	sink := opts.toastSink
	if sink == nil {
		sink = newTrayToastSink(nil)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hInstance, _, err := procGetModuleHandleW.Call(0)
	if hInstance == 0 {
		return fmt.Errorf("GetModuleHandleW: %w", err)
	}
	if err := ensureTrayWindowClass(hInstance); err != nil {
		return err
	}

	iconGreen, err := createCircleIcon(0x22, 0xC5, 0x5E, 0x15, 0x80, 0x3D)
	if err != nil {
		return fmt.Errorf("create green tray icon: %w", err)
	}
	iconYellow, err := createCircleIcon(0xF5, 0x9E, 0x0B, 0xB4, 0x53, 0x09)
	if err != nil {
		destroyIconHandle(iconGreen)
		return fmt.Errorf("create yellow tray icon: %w", err)
	}
	iconRed, err := createCircleIcon(0xEF, 0x44, 0x44, 0xB9, 0x1C, 0x1C)
	if err != nil {
		destroyIconHandle(iconGreen)
		destroyIconHandle(iconYellow)
		return fmt.Errorf("create red tray icon: %w", err)
	}

	tr := &trayRuntime{
		opts:          opts,
		iconGreen:     iconGreen,
		iconYellow:    iconYellow,
		iconRed:       iconRed,
		nowFn:         func() time.Time { return time.Now().UTC() },
		currentState:  state.Default(),
		prevPausedIDs: make(map[string]struct{}),
		toastSink:     sink,
		probeWakeCh:   make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
	}
	defer tr.destroyIcons()

	classPtr, err := windows.UTF16PtrFromString(trayClassName)
	if err != nil {
		return err
	}
	titlePtr, err := windows.UTF16PtrFromString("Antigravity Watchdog Tray")
	if err != nil {
		return err
	}

	hwnd, _, createErr := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(classPtr)),
		uintptr(unsafe.Pointer(titlePtr)),
		0,
		0, 0, 0, 0,
		0,
		0,
		hInstance,
		0,
	)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowExW: %w", createErr)
	}

	tr.hwnd = hwnd
	activeTrays.Store(hwnd, tr)
	defer activeTrays.Delete(hwnd)

	tr.refreshStatusOnce(opts.directControl == nil)
	tr.refreshTodayTokensIfDue(true)
	tr.syncNotifyIcon(false)
	sink.attachWindow(hwnd)
	defer sink.detachWindow()

	_, _, _ = procSetTimer.Call(hwnd, timerRefreshID, uintptr(timerRefreshMs), 0)
	defer func() {
		_, _, _ = procKillTimer.Call(hwnd, timerRefreshID)
	}()

	tr.startBackgroundWorkers()
	defer tr.stopWorkers()

	if opts.stopSignal != nil {
		go func() {
			select {
			case <-opts.stopSignal:
				_, _, _ = procPostMessageW.Call(hwnd, wmClose, 0, 0)
			case <-tr.stopCh:
			}
		}()
	}

	var msg winMsg
	for {
		ret, _, msgErr := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		r := int32(ret)
		if r == 0 {
			break
		}
		if r < 0 {
			return fmt.Errorf("GetMessageW: %w", msgErr)
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	return nil
}

func (tr *trayRuntime) startBackgroundWorkers() {
	tr.wg.Add(2)

	// Status poller keeps icon/tooltip/toast transitions current without blocking UI thread.
	go func() {
		defer tr.wg.Done()
		ticker := time.NewTicker(trayStatusPollInterval)
		defer ticker.Stop()

		emitToasts := tr.opts.directControl == nil
		for {
			select {
			case <-tr.stopCh:
				return
			case <-ticker.C:
				changed := tr.refreshStatusOnce(emitToasts)
				tr.refreshTodayTokensIfDue(false)
				if changed {
					_, _, _ = procPostMessageW.Call(tr.hwnd, wmAppRefresh, 0, 0)
				}
			}
		}
	}()

	// User-session HTTPS probe runner inherits Session 1+ WinINET proxy & TUN routing natively.
	go func() {
		defer tr.wg.Done()
		tr.runProbeLoop()
	}()
}

func (tr *trayRuntime) stopWorkers() {
	tr.stopOnce.Do(func() {
		close(tr.stopCh)
	})
	tr.wg.Wait()
}

func (tr *trayRuntime) now() time.Time {
	if tr.nowFn != nil {
		return tr.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (tr *trayRuntime) wakeProbeLoop() {
	if tr.probeWakeCh == nil {
		return
	}
	select {
	case tr.probeWakeCh <- struct{}{}:
	default:
	}
}

func (tr *trayRuntime) runProbeLoop() {
	if len(tr.opts.cfg.Probe.Endpoints) == 0 {
		return
	}

	// Probe immediately on launch so the menu displays live reachability right away.
	tr.executeSingleProbe()

	for {
		waitDur := tr.nextProbeInterval()
		timer := time.NewTimer(waitDur)
		select {
		case <-tr.stopCh:
			timer.Stop()
			return
		case <-tr.probeWakeCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			tr.executeSingleProbe()
		case <-timer.C:
			tr.executeSingleProbe()
		}
	}
}

func (tr *trayRuntime) nextProbeInterval() time.Duration {
	activeSec := tr.opts.cfg.Probe.ActiveIntervalSec
	if activeSec <= 0 {
		activeSec = int(trayDefaultActiveProbe / time.Second)
	}
	idleSec := tr.opts.cfg.Probe.IdleIntervalSec
	if idleSec <= 0 {
		idleSec = int(trayDefaultIdleProbe / time.Second)
	}

	now := tr.now()
	tr.mu.Lock()
	active := isProbeActiveState(tr.currentState) ||
		(!tr.lastActivitySeen.IsZero() && now.Sub(tr.lastActivitySeen) <= trayActiveCooldown)
	tr.mu.Unlock()

	if active {
		return time.Duration(activeSec) * time.Second
	}
	return time.Duration(idleSec) * time.Second
}

func isProbeActiveState(st state.State) bool {
	return len(st.InFlightConversations) > 0 || st.GlobalState == state.StateDegraded
}

func (tr *trayRuntime) executeSingleProbe() {
	timeout := time.Duration(tr.opts.cfg.Probe.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = trayDefaultProbeTO
	}
	proxyURL := resolveTrayProxyURL(tr.opts.cfg)

	ctx, cancel := context.WithTimeout(context.Background(), timeout+time.Second)
	probeCheck := tr.probeFn
	if probeCheck == nil {
		probeCheck = probe.CheckEndpoints
	}
	ok, errSummary := probeCheck(ctx, tr.opts.cfg.Probe.Endpoints, proxyURL, timeout)
	cancel()

	now := tr.now()
	tr.mu.Lock()
	tr.probeKnown = true
	tr.probeOK = ok
	if ok {
		tr.lastProbeSuccess = now
	}
	tr.mu.Unlock()

	_, _ = tr.callIPC(ipc.Message{
		Op: ipc.OpProbeReport,
		Probe: &ipc.ProbeReport{
			Reachable:    ok,
			ErrorSummary: errSummary,
			CheckedAt:    now.Format(time.RFC3339),
			Source:       "tray",
		},
	}, trayIPCCallTimeout)

	if tr.hwnd != 0 {
		_, _, _ = procPostMessageW.Call(tr.hwnd, wmAppRefresh, 0, 0)
	}
}

func resolveTrayProxyURL(cfg config.Config) *url.URL {
	if sid := strings.TrimSpace(cfg.UserSID); sid != "" {
		if u, err := probe.ReadUserProxyFromHKU(sid); err == nil && u != nil {
			return u
		}
	}
	if tu, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil && tu != nil && tu.User.Sid != nil {
		if u, err := probe.ReadUserProxyFromHKU(tu.User.Sid.String()); err == nil && u != nil {
			return u
		}
	}
	for _, rawEndpoint := range cfg.Probe.Endpoints {
		if parsed, err := url.Parse(strings.TrimSpace(rawEndpoint)); err == nil && parsed.Host != "" {
			if proxyURL, err := http.ProxyFromEnvironment(&http.Request{URL: parsed}); err == nil && proxyURL != nil {
				return proxyURL
			}
		}
	}
	return nil
}

func (tr *trayRuntime) callIPC(msg ipc.Message, timeout time.Duration) (ipc.Reply, error) {
	if tr.opts.directControl != nil {
		return tr.opts.directControl(msg), nil
	}
	return ipc.Call(tr.opts.pipeName, msg, timeout)
}

func (tr *trayRuntime) refreshStatusOnce(emitTransitionToasts bool) bool {
	sinceAlertID := ^uint64(0)
	if emitTransitionToasts {
		tr.mu.Lock()
		if tr.hasAlertCursor {
			sinceAlertID = tr.lastSeenAlertID
		}
		tr.mu.Unlock()
	}

	st, alerts, latestAlertID, fromIPC, ok := tr.fetchStatus(sinceAlertID)
	if !ok {
		return false
	}

	var pendingAlerts []ipc.ToastAlert
	emitStateDiffToasts := emitTransitionToasts

	if emitTransitionToasts && fromIPC {
		tr.mu.Lock()
		if !tr.hasAlertCursor {
			tr.hasAlertCursor = true
			tr.lastSeenAlertID = latestAlertID
		} else {
			if latestAlertID < tr.lastSeenAlertID && sinceAlertID > 0 {
				tr.lastSeenAlertID = 0
				tr.mu.Unlock()
				if latestAlertID > 0 {
					if st2, alerts2, latest2, fromIPC2, ok2 := tr.fetchStatus(0); ok2 && fromIPC2 {
						st = st2
						alerts = alerts2
						latestAlertID = latest2
					}
				}
				tr.mu.Lock()
			}
			for _, a := range alerts {
				if a.ID > tr.lastSeenAlertID {
					pendingAlerts = append(pendingAlerts, a)
					tr.lastSeenAlertID = a.ID
				}
			}
			if latestAlertID > tr.lastSeenAlertID {
				tr.lastSeenAlertID = latestAlertID
			}
			emitStateDiffToasts = false
		}
		tr.mu.Unlock()
	}

	changed, transitionToasts := tr.applyStateObservation(st, emitStateDiffToasts)
	for _, a := range pendingAlerts {
		tr.toastSink.NotifyAlert(toastMessage{
			level:     a.Level,
			title:     a.Title,
			body:      a.Body,
			metric:    a.Metric,
			convID:    a.ConversationID,
			convLabel: a.ConvLabel,
			toolName:  a.ToolName,
		})
	}
	for _, t := range transitionToasts {
		tr.toastSink.NotifyAlert(t)
	}
	return changed
}

func (tr *trayRuntime) applyStateObservation(st state.State, emitTransitionToasts bool) (bool, []toastMessage) {
	now := tr.now()
	var toasts []toastMessage
	var wakeProbe bool

	tr.mu.Lock()
	prev := tr.currentState
	wasInit := tr.hasStatusInit
	changed := !wasInit ||
		prev.GlobalState != st.GlobalState ||
		prev.WFPGateActive != st.WFPGateActive ||
		prev.BehaviorGuardActive != st.BehaviorGuardActive ||
		prev.TripID != st.TripID ||
		len(prev.InFlightConversations) != len(st.InFlightConversations) ||
		len(prev.PausedConversations) != len(st.PausedConversations) ||
		alertPrefsChanged(prev.AlertPreferences, st.AlertPreferences) ||
		lastToolAlertChanged(prev.LastToolAlert, st.LastToolAlert)

	if !wasInit {
		if isProbeActiveState(st) {
			tr.lastActivitySeen = now
		}
	} else {
		if detectRealActivity(prev, st) {
			tr.lastActivitySeen = now
		}
		if (!isProbeActiveState(prev) && isProbeActiveState(st)) ||
			(len(prev.InFlightConversations) == 0 && len(st.InFlightConversations) > 0) {
			wakeProbe = true
		}
	}

	if emitTransitionToasts {
		toasts = tr.detectTransitionToastsLocked(st)
	}

	tr.currentState = st
	tr.hasStatusInit = true
	tr.prevGlobalState = st.GlobalState
	tr.prevTripID = st.TripID
	tr.prevPausedIDs = make(map[string]struct{}, len(st.PausedConversations))
	for convID := range st.PausedConversations {
		tr.prevPausedIDs[convID] = struct{}{}
	}
	tr.mu.Unlock()

	if wakeProbe {
		tr.wakeProbeLoop()
	}
	return changed, toasts
}

func detectRealActivity(prev, next state.State) bool {
	if len(next.InFlightConversations) > 0 {
		return true
	}
	if len(prev.InFlightConversations) > 0 && len(next.InFlightConversations) == 0 {
		return true
	}
	if next.GlobalState != prev.GlobalState {
		return true
	}
	if !inFlightKeysEqual(prev.InFlightConversations, next.InFlightConversations) {
		return true
	}
	if !pausedMapsEqual(prev.PausedConversations, next.PausedConversations) {
		return true
	}
	if !faultSlicesEqual(prev.RecentFaults, next.RecentFaults) {
		return true
	}
	return false
}

func inFlightKeysEqual(a, b map[string]state.InFlightConversation) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func pausedMapsEqual(a, b map[string]state.PausedConversation) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va != vb {
			return false
		}
	}
	return true
}

func alertPrefsChanged(a, b state.AlertPreferences) bool {
	if !boolPtrEqual(a.BehaviorGuardEnabled, b.BehaviorGuardEnabled) {
		return true
	}
	if a.MuteBehaviorAlerts != b.MuteBehaviorAlerts {
		return true
	}
	if len(a.IgnoredTools) != len(b.IgnoredTools) {
		return true
	}
	for i := range a.IgnoredTools {
		if a.IgnoredTools[i] != b.IgnoredTools[i] {
			return true
		}
	}
	if len(a.IgnoredConversations) != len(b.IgnoredConversations) {
		return true
	}
	for k, va := range a.IgnoredConversations {
		if vb, ok := b.IgnoredConversations[k]; !ok || va != vb {
			return true
		}
	}
	return false
}

func boolPtrEqual(a, b *bool) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func lastToolAlertChanged(a, b *state.ToolAlertSummary) bool {
	if a == nil && b == nil {
		return false
	}
	if a == nil || b == nil {
		return true
	}
	return *a != *b
}

func faultSlicesEqual(a, b []state.FaultRecord) bool {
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

func (tr *trayRuntime) refreshTodayTokensIfDue(force bool) {
	now := time.Now()
	tr.mu.Lock()
	due := force || tr.lastTokenEstimate.IsZero() || now.Sub(tr.lastTokenEstimate) >= trayTokenEstimatePeriod
	geminiRoot := tr.opts.cfg.GeminiRoot
	tr.mu.Unlock()

	if !due {
		return
	}
	tokens := EstimateTodayTokens(geminiRoot, now)

	tr.mu.Lock()
	tr.todayTokens = tokens
	tr.lastTokenEstimate = now
	tr.mu.Unlock()
}

func (tr *trayRuntime) detectTransitionToastsLocked(st state.State) []toastMessage {
	var out []toastMessage

	if !tr.hasStatusInit {
		if st.GlobalState == state.StateTripped {
			out = append(out, toastMessage{
				level: engine.ToastLevelCritical,
				title: fmt.Sprintf("Watchdog 当前处于熔断状态 [%s]", nonEmptyString(st.TripCategory, "TRIPPED")),
				body:  fmt.Sprintf("Trip ID: %s | 原因：%s", st.TripID, st.TripReason),
			})
		}
		return out
	}

	if st.GlobalState != tr.prevGlobalState || (st.GlobalState == state.StateTripped && st.TripID != tr.prevTripID) {
		switch st.GlobalState {
		case state.StateTripped:
			out = append(out, toastMessage{
				level: engine.ToastLevelCritical,
				title: fmt.Sprintf("Watchdog 已全局熔断 [%s]", nonEmptyString(st.TripCategory, "TRIPPED")),
				body:  fmt.Sprintf("Trip ID: %s | 原因：%s", st.TripID, st.TripReason),
			})
		case state.StateDegraded:
			if tr.prevGlobalState == state.StateNormal {
				out = append(out, toastMessage{
					level: engine.ToastLevelWarn,
					title: "Watchdog 网络波动预警",
					body:  "检测到上游网络或连接异常，已进入波动观察期",
				})
			}
		case state.StateNormal:
			switch tr.prevGlobalState {
			case state.StateTripped:
				out = append(out, toastMessage{
					level: engine.ToastLevelInfo,
					title: "Watchdog 已解锁",
					body:  "Watchdog 已手动解锁，可重新在 Antigravity 中发起任务",
				})
			case state.StateDegraded:
				out = append(out, toastMessage{
					level: engine.ToastLevelInfo,
					title: "Watchdog 网络恢复",
					body:  "网络观察期结束，已自动恢复正常监控状态",
				})
			}
		}
	}

	pausedIDs := make([]string, 0, len(st.PausedConversations))
	for convID := range st.PausedConversations {
		if _, seen := tr.prevPausedIDs[convID]; !seen {
			pausedIDs = append(pausedIDs, convID)
		}
	}
	sort.Strings(pausedIDs)
	for _, convID := range pausedIDs {
		p := st.PausedConversations[convID]
		convDisplay := strings.TrimSpace(p.Label)
		if convDisplay == "" {
			convDisplay = convID
		}
		out = append(out, toastMessage{
			level: engine.ToastLevelWarn,
			title: "Watchdog 单任务保护暂停",
			body:  fmt.Sprintf("会话 %s 已暂停：%s", convDisplay, p.Reason),
		})
	}

	return out
}

func (tr *trayRuntime) fetchStatus(sinceAlertID uint64) (state.State, []ipc.ToastAlert, uint64, bool, bool) {
	reply, err := tr.callIPC(ipc.Message{
		Op:           ipc.OpStatus,
		SinceAlertID: sinceAlertID,
	}, trayStatusCallTimeout)
	if err == nil && reply.OK && reply.State != nil {
		return *reply.State, reply.Alerts, reply.LatestAlertID, true, true
	}

	statePath := filepath.Join(tr.opts.dataDir, "state.json")
	if st, loadErr := state.Load(statePath); loadErr == nil {
		return st, nil, 0, false, true
	}
	return state.State{}, nil, 0, false, false
}

func (tr *trayRuntime) snapshotMenuModel() TrayMenuModel {
	tr.mu.Lock()
	st := tr.currentState
	probeOK := tr.probeOK
	probeKnown := tr.probeKnown
	lastSuccess := tr.lastProbeSuccess
	todayTokens := tr.todayTokens
	tr.mu.Unlock()

	latestIncident := FindLatestIncidentFile(filepath.Join(tr.opts.dataDir, "incidents"))
	return BuildTrayMenuModel(st, probeOK, probeKnown, lastSuccess, latestIncident, todayTokens)
}

func (tr *trayRuntime) iconForState(gs state.GlobalState) uintptr {
	switch gs {
	case state.StateTripped:
		return tr.iconRed
	case state.StateDegraded:
		return tr.iconYellow
	default:
		return tr.iconGreen
	}
}

func (tr *trayRuntime) syncNotifyIcon(forceAdd bool) {
	model := tr.snapshotMenuModel()
	var nid notifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = tr.hwnd
	nid.UID = trayIconID
	nid.UFlags = nifMessage | nifIcon | nifTip
	nid.UCallbackMessage = wmAppTray
	nid.HIcon = tr.iconForState(model.State)
	copyUTF16(nid.SzTip[:], model.Tooltip)

	msg := uint32(nimModify)
	if forceAdd || !tr.iconAdded {
		msg = nimAdd
	}
	ret, _, _ := procShellNotifyIconW.Call(uintptr(msg), uintptr(unsafe.Pointer(&nid)))
	if ret != 0 {
		tr.iconAdded = true
	} else if msg == nimModify {
		// Retry NIM_ADD if explorer restarted or icon registration was lost.
		retAdd, _, _ := procShellNotifyIconW.Call(uintptr(nimAdd), uintptr(unsafe.Pointer(&nid)))
		tr.iconAdded = retAdd != 0
	}
}

func (tr *trayRuntime) flushToasts() {
	toasts := tr.toastSink.drain()
	if len(toasts) == 0 {
		return
	}
	model := tr.snapshotMenuModel()
	iconHandle := tr.iconForState(model.State)

	var lastToast toastMessage
	var hasLast bool
	for _, t := range toasts {
		var nid notifyIconDataW
		nid.CbSize = uint32(unsafe.Sizeof(nid))
		nid.HWnd = tr.hwnd
		nid.UID = trayIconID
		nid.UFlags = nifMessage | nifIcon | nifTip | nifInfo
		nid.UCallbackMessage = wmAppTray
		nid.HIcon = iconHandle
		copyUTF16(nid.SzTip[:], model.Tooltip)
		copyUTF16(nid.SzInfoTitle[:], truncateUTF16Units(t.title, 63))
		copyUTF16(nid.SzInfo[:], truncateUTF16Units(t.body, 255))
		nid.DwInfoFlags = infoFlagForLevel(t.level)

		msg := uint32(nimModify)
		if !tr.iconAdded {
			msg = nimAdd
		}
		ret, _, _ := procShellNotifyIconW.Call(uintptr(msg), uintptr(unsafe.Pointer(&nid)))
		if ret != 0 {
			tr.iconAdded = true
		}
		lastToast = t
		hasLast = true
	}
	if hasLast {
		tr.mu.Lock()
		tr.lastShownToast = lastToast
		tr.mu.Unlock()
	}
}

func infoFlagForLevel(level string) uint32 {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case engine.ToastLevelCritical, "error":
		return niifError
	case engine.ToastLevelWarn, "warning":
		return niifWarning
	default:
		return niifInfo
	}
}

func (tr *trayRuntime) removeTrayIcon() {
	if !tr.iconAdded || tr.hwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = tr.hwnd
	nid.UID = trayIconID
	_, _, _ = procShellNotifyIconW.Call(uintptr(nimDelete), uintptr(unsafe.Pointer(&nid)))
	tr.iconAdded = false
}

func (tr *trayRuntime) showContextMenu() {
	// Refresh immediately if Service is reachable so right-click always reflects latest state.
	tr.refreshStatusOnce(tr.opts.directControl == nil)
	model := tr.snapshotMenuModel()
	tr.syncNotifyIcon(false)

	hMenu, err := buildWin32PopupMenu(model)
	if err != nil {
		return
	}
	defer func() {
		_, _, _ = procDestroyMenu.Call(hMenu)
	}()

	var pt winPoint
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	_, _, _ = procSetForegroundWindow.Call(tr.hwnd)

	selected, _, _ := procTrackPopupMenu.Call(
		hMenu,
		tpmRightAlign|tpmBottomAlign|tpmReturnCmd|tpmNonotify,
		uintptr(pt.X),
		uintptr(pt.Y),
		0,
		tr.hwnd,
		0,
	)
	_, _, _ = procPostMessageW.Call(tr.hwnd, wmNull, 0, 0)

	if selected != 0 {
		tr.handleMenuCommand(model, uint16(selected))
	}
}

func buildWin32PopupMenu(model TrayMenuModel) (uintptr, error) {
	hMenu, _, err := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return 0, fmt.Errorf("CreatePopupMenu: %w", err)
	}

	for _, item := range model.Items {
		switch item.Kind {
		case TrayItemSeparator:
			_, _, _ = procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)

		case TrayItemInfo, TrayItemAction:
			flags := uint32(mfString)
			if !item.Enabled {
				flags |= mfGrayed | mfDisabled
			}
			if item.Checked {
				flags |= mfChecked
			}
			textPtr, _ := windows.UTF16PtrFromString(item.Text)
			_, _, _ = procAppendMenuW.Call(hMenu, uintptr(flags), uintptr(item.ID), uintptr(unsafe.Pointer(textPtr)))

		case TrayItemSubmenu:
			subMenu, _, _ := procCreatePopupMenu.Call()
			if subMenu == 0 {
				continue
			}
			if len(item.Children) == 0 {
				emptyPtr, _ := windows.UTF16PtrFromString("(当前无暂停会话)")
				_, _, _ = procAppendMenuW.Call(subMenu, mfString|mfGrayed|mfDisabled, 0, uintptr(unsafe.Pointer(emptyPtr)))
			} else {
				for _, child := range item.Children {
					if child.Kind == TrayItemSeparator {
						_, _, _ = procAppendMenuW.Call(subMenu, mfSeparator, 0, 0)
						continue
					}
					childFlags := uint32(mfString)
					if !child.Enabled {
						childFlags |= mfGrayed | mfDisabled
					}
					if child.Checked {
						childFlags |= mfChecked
					}
					childPtr, _ := windows.UTF16PtrFromString(child.Text)
					_, _, _ = procAppendMenuW.Call(subMenu, uintptr(childFlags), uintptr(child.ID), uintptr(unsafe.Pointer(childPtr)))
				}
			}
			parentFlags := uint32(mfString | mfPopup)
			if !item.Enabled {
				parentFlags |= mfGrayed | mfDisabled
			}
			parentPtr, _ := windows.UTF16PtrFromString(item.Text)
			_, _, _ = procAppendMenuW.Call(hMenu, uintptr(parentFlags), subMenu, uintptr(unsafe.Pointer(parentPtr)))
		}
	}

	return hMenu, nil
}

func (tr *trayRuntime) handleMenuCommand(model TrayMenuModel, cmdID uint16) {
	action, convID, target := resolveMenuCommand(model, cmdID)
	switch action {
	case "trip":
		reply, err := tr.callIPC(ipc.Message{
			Op:     ipc.OpTrip,
			Reason: "tray manual emergency stop",
		}, trayIPCCallTimeout)
		if err != nil || !reply.OK {
			errMsg := formatIPCActionError("紧急停止失败", err, reply.Error)
			showMessageBox(tr.hwnd, errMsg, "Antigravity Watchdog", mbIconError|mbSetForeground)
			return
		}
		tr.refreshStatusOnce(false)
		tr.syncNotifyIcon(false)

	case "unlock":
		prompt := "确认手动解锁并恢复监控吗？\n\n"
		if model.State == state.StateTripped {
			prompt += "当前处于全局熔断锁定状态。解锁后将解除 WFP 断网闸门，允许后续新任务重新运行（已中止的旧对话不会自动续跑）。"
		} else {
			prompt += "这将清除当前波动/故障计数与全部暂停锁定并恢复 NORMAL 状态。"
		}
		res := showMessageBox(tr.hwnd, prompt, "Antigravity Watchdog — 手动解锁确认", mbYesNo|mbIconWarning|mbSetForeground)
		if res != idYes {
			return
		}
		reply, err := tr.callIPC(ipc.Message{
			Op:     ipc.OpUnlock,
			Reason: "tray-user",
		}, trayIPCCallTimeout)
		if err != nil || !reply.OK {
			errMsg := formatIPCActionError("手动解锁失败", err, reply.Error)
			showMessageBox(tr.hwnd, errMsg, "Antigravity Watchdog", mbIconError|mbSetForeground)
			return
		}
		tr.refreshStatusOnce(false)
		tr.syncNotifyIcon(false)

	case "resume_conversation":
		reply, err := tr.callIPC(ipc.Message{
			Op:               ipc.OpResumeConversation,
			ConversationID:   convID,
			GrantExtraBudget: true,
		}, trayIPCCallTimeout)
		if err != nil || !reply.OK {
			errMsg := formatIPCActionError("解除单会话暂停失败", err, reply.Error)
			showMessageBox(tr.hwnd, errMsg, "Antigravity Watchdog", mbIconError|mbSetForeground)
			return
		}
		tr.refreshStatusOnce(false)
		tr.syncNotifyIcon(false)

	case "toggle_mute":
		tr.applyAlertPrefUpdate("切换静音状态失败", ipc.AlertPrefUpdate{Action: "toggle_mute"})

	case "toggle_behavior_guard":
		tr.applyAlertPrefUpdate("切换单任务保护失败", ipc.AlertPrefUpdate{Action: "toggle_behavior_guard"})

	case "ignore_last_tool", "unignore_tool":
		ipcAction := "ignore_tool"
		errPrefix := "设置忽略工具失败"
		if action == "unignore_tool" {
			ipcAction = "unignore_tool"
			errPrefix = "恢复工具提示失败"
		}
		tr.applyAlertPrefUpdate(errPrefix, ipc.AlertPrefUpdate{
			Action:   ipcAction,
			ToolName: target,
		})

	case "ignore_last_conv", "unignore_conv":
		ipcAction := "ignore_conv"
		errPrefix := "设置忽略对话失败"
		if action == "unignore_conv" {
			ipcAction = "unignore_conv"
			errPrefix = "恢复对话提示失败"
		}
		tr.applyAlertPrefUpdate(errPrefix, ipc.AlertPrefUpdate{
			Action:         ipcAction,
			ConversationID: convID,
			Label:          target,
		})

	case "clear_ignores":
		tr.applyAlertPrefUpdate("清空忽略设置失败", ipc.AlertPrefUpdate{Action: "clear_all"})

	case "open_incident":
		incidentPath := model.LatestIncident
		if incidentPath == "" {
			incidentPath = FindLatestIncidentFile(filepath.Join(tr.opts.dataDir, "incidents"))
		}
		if incidentPath == "" {
			showMessageBox(tr.hwnd, "当前尚无事故报告文件。", "Antigravity Watchdog", mbIconWarning|mbSetForeground)
			return
		}
		tr.openPathWithShell(incidentPath, false)

	case "open_logs":
		logsDir := filepath.Join(tr.opts.dataDir, "logs")
		tr.openPathWithShell(logsDir, true)

	case "open_config":
		cfgPath := filepath.Join(tr.opts.dataDir, "config.json")
		tr.openPathWithShell(cfgPath, false)

	case "exit":
		_, _, _ = procPostMessageW.Call(tr.hwnd, wmClose, 0, 0)
	}
}

func (tr *trayRuntime) openPathWithShell(target string, isDir bool) {
	info, err := os.Stat(target)
	if err != nil {
		if isDir {
			if _, dataErr := os.Stat(tr.opts.dataDir); dataErr == nil {
				target = tr.opts.dataDir
			} else {
				showMessageBox(tr.hwnd, fmt.Sprintf("目录不存在：%s", target), "Antigravity Watchdog", mbIconWarning|mbSetForeground)
				return
			}
		} else {
			showMessageBox(tr.hwnd, fmt.Sprintf("文件不存在：%s", target), "Antigravity Watchdog", mbIconWarning|mbSetForeground)
			return
		}
	} else if isDir && !info.IsDir() {
		target = filepath.Dir(target)
	}

	opPtr, _ := windows.UTF16PtrFromString("open")
	filePtr, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return
	}
	ret, _, _ := procShellExecuteW.Call(
		tr.hwnd,
		uintptr(unsafe.Pointer(opPtr)),
		uintptr(unsafe.Pointer(filePtr)),
		0,
		0,
		swShowNormal,
	)
	if ret <= 32 {
		if isDir {
			_ = exec.Command("explorer.exe", target).Start()
		} else {
			_ = exec.Command("notepad.exe", target).Start()
		}
	}
}

func (tr *trayRuntime) applyAlertPrefUpdate(errPrefix string, upd ipc.AlertPrefUpdate) bool {
	reply, err := tr.callIPC(ipc.Message{
		Op:        ipc.OpUpdateAlertPrefs,
		AlertPref: &upd,
	}, trayIPCCallTimeout)
	if err != nil || !reply.OK {
		errMsg := formatIPCActionError(errPrefix, err, reply.Error)
		showMessageBox(tr.hwnd, errMsg, "Antigravity Watchdog", mbIconError|mbSetForeground)
		return false
	}
	tr.refreshStatusOnce(false)
	tr.syncNotifyIcon(false)
	return true
}

func (tr *trayRuntime) handleBalloonClick() {
	tr.mu.Lock()
	toast := tr.lastShownToast
	tr.mu.Unlock()

	if toast.metric != "repeat_tool" || strings.TrimSpace(toast.convID) == "" {
		tr.showContextMenu()
		return
	}

	convLabel := strings.TrimSpace(toast.convLabel)
	if convLabel == "" {
		convLabel = toast.convID
	}
	prompt := fmt.Sprintf(
		"检测到该对话触发重复工具调用提醒：\n\n对话：%s\n完整编号：%s\n工具：%s\n\n是否【忽略该对话】的重复工具调用提醒？\n（仅屏蔽此对话的“重复调用”提醒，全局网络熔断与单任务预算保护仍正常生效；之后也可在托盘「提示与忽略设置」中随时恢复。）",
		convLabel,
		toast.convID,
		nonEmptyString(toast.toolName, "未知工具"),
	)
	res := showMessageBox(tr.hwnd, prompt, "Antigravity Watchdog — 忽略对话提醒", mbYesNo|mbIconWarning|mbSetForeground)
	if res != idYes {
		return
	}
	tr.applyAlertPrefUpdate("设置忽略对话失败", ipc.AlertPrefUpdate{
		Action:         "ignore_conv",
		ConversationID: toast.convID,
		Label:          convLabel,
	})
}

func formatIPCActionError(prefix string, callErr error, replyErr string) string {
	switch {
	case callErr != nil:
		return fmt.Sprintf("%s：无法连接 Watchdog 后台服务（%v）。", prefix, callErr)
	case strings.TrimSpace(replyErr) != "":
		return fmt.Sprintf("%s：%s", prefix, replyErr)
	default:
		return prefix + "：未知错误。"
	}
}

func showMessageBox(hwnd uintptr, text, caption string, flags uint32) int32 {
	textPtr, _ := windows.UTF16PtrFromString(text)
	capPtr, _ := windows.UTF16PtrFromString(caption)
	ret, _, _ := procMessageBoxW.Call(
		hwnd,
		uintptr(unsafe.Pointer(textPtr)),
		uintptr(unsafe.Pointer(capPtr)),
		uintptr(flags),
	)
	return int32(ret)
}

func trayWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	val, ok := activeTrays.Load(hwnd)
	if ok {
		tr := val.(*trayRuntime)
		uMsg := uint32(msg)
		if taskbarCreatedMsg != 0 && uMsg == taskbarCreatedMsg {
			tr.syncNotifyIcon(true)
			return 0
		}
		switch uMsg {
		case wmAppTray:
			event := uint32(lParam & 0xFFFF)
			switch event {
			case wmRButtonUp, wmLButtonUp, wmLButtonDblClk, wmContextMenu:
				tr.showContextMenu()
			case ninBalloonUserClick:
				tr.handleBalloonClick()
			}
			return 0
		case wmAppNotify:
			tr.flushToasts()
			return 0
		case wmAppRefresh:
			tr.syncNotifyIcon(false)
			return 0
		case wmTimer:
			if wParam == timerRefreshID {
				tr.syncNotifyIcon(false)
				tr.flushToasts()
			}
			return 0
		case wmClose:
			_, _, _ = procDestroyWindow.Call(hwnd)
			return 0
		case wmDestroy:
			tr.removeTrayIcon()
			_, _, _ = procPostQuitMessage.Call(0)
			return 0
		}
	}

	ret, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return ret
}

func createCircleIcon(fillR, fillG, fillB, borderR, borderG, borderB uint8) (uintptr, error) {
	bi := bitmapInfo{
		BmiHeader: bitmapInfoHeader{
			BiSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
			BiWidth:       trayIconSize,
			BiHeight:      -trayIconSize, // top-down DIB
			BiPlanes:      1,
			BiBitCount:    32,
			BiCompression: biRGB,
		},
	}

	var bitsPtr unsafe.Pointer
	hColor, _, callErr := procCreateDIBSection.Call(
		0,
		uintptr(unsafe.Pointer(&bi)),
		dibRGBColors,
		uintptr(unsafe.Pointer(&bitsPtr)),
		0,
		0,
	)
	if hColor == 0 || bitsPtr == nil {
		return 0, fmt.Errorf("CreateDIBSection: %w", callErr)
	}
	defer func() {
		_, _, _ = procDeleteObject.Call(hColor)
	}()

	pixels := unsafe.Slice((*uint32)(bitsPtr), trayIconSize*trayIconSize)
	maskStride := trayIconSize / 8
	maskBits := make([]byte, trayIconSize*maskStride)

	const (
		center     = 15.5
		outerRad   = 12.2
		borderEdge = 10.2
	)

	for y := 0; y < trayIconSize; y++ {
		for x := 0; x < trayIconSize; x++ {
			dx := float64(x) - center
			dy := float64(y) - center
			dist := math.Hypot(dx, dy)

			alpha := clamp01(outerRad + 0.7 - dist)
			if alpha <= 0 {
				pixels[y*trayIconSize+x] = 0
				maskBits[y*maskStride+(x/8)] |= 1 << (7 - uint(x%8))
				continue
			}

			borderMix := clamp01((dist - borderEdge) / 1.4)
			r := float64(fillR)*(1-borderMix) + float64(borderR)*borderMix
			g := float64(fillG)*(1-borderMix) + float64(borderG)*borderMix
			b := float64(fillB)*(1-borderMix) + float64(borderB)*borderMix

			// Subtle top-left highlight for legibility across light/dark taskbars.
			if borderMix < 0.3 && dx < 0 && dy < 0 {
				hl := clamp01(1.0 - dist/9.0) * 0.18
				r = r + (255-r)*hl
				g = g + (255-g)*hl
				b = b + (255-b)*hl
			}

			a8 := uint8(math.Round(alpha * 255))
			pr := uint8(math.Round(r * alpha))
			pg := uint8(math.Round(g * alpha))
			pb := uint8(math.Round(b * alpha))
			pixels[y*trayIconSize+x] = (uint32(a8) << 24) | (uint32(pr) << 16) | (uint32(pg) << 8) | uint32(pb)
		}
	}

	hMask, _, maskErr := procCreateBitmap.Call(
		trayIconSize,
		trayIconSize,
		1,
		1,
		uintptr(unsafe.Pointer(&maskBits[0])),
	)
	if hMask == 0 {
		return 0, fmt.Errorf("CreateBitmap: %w", maskErr)
	}
	defer func() {
		_, _, _ = procDeleteObject.Call(hMask)
	}()

	ii := iconInfo{
		FIcon:    1,
		HbmMask:  hMask,
		HbmColor: hColor,
	}
	hIcon, _, iconErr := procCreateIconIndirect.Call(uintptr(unsafe.Pointer(&ii)))
	if hIcon == 0 {
		return 0, fmt.Errorf("CreateIconIndirect: %w", iconErr)
	}
	return hIcon, nil
}

func (tr *trayRuntime) destroyIcons() {
	destroyIconHandle(tr.iconGreen)
	destroyIconHandle(tr.iconYellow)
	destroyIconHandle(tr.iconRed)
	tr.iconGreen = 0
	tr.iconYellow = 0
	tr.iconRed = 0
}

func destroyIconHandle(hIcon uintptr) {
	if hIcon != 0 {
		_, _, _ = procDestroyIcon.Call(hIcon)
	}
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func copyUTF16(dst []uint16, s string) {
	if len(dst) == 0 {
		return
	}
	for i := range dst {
		dst[i] = 0
	}
	units := utf16.Encode([]rune(s))
	n := len(units)
	if n >= len(dst) {
		n = len(dst) - 1
	}
	copy(dst[:n], units[:n])
	dst[n] = 0
}

func nonEmptyString(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}
