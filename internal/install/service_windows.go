package install

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	DefaultInstallDir = `C:\Program Files\AntigravityWatchdog`
	DefaultDataDir    = `C:\ProgramData\AntigravityWatchdog`

	ServiceName        = "AntigravityWatchdog"
	ServiceDisplayName = "Antigravity Watchdog"
	ServiceDescription = "Monitors Antigravity execution health, enforces behavioral guardrails, and gates runaway upstream traffic."
	TrayTaskName       = "AntigravityWatchdogTray"
)

// InstallOptions configures installation of Antigravity Watchdog.
type InstallOptions struct {
	InstallDir        string
	DataDir           string
	WatchdogExePath   string
	HookExePath       string
	StageBinaries     bool
	SourceWatchdogExe string
	SourceHookExe     string
	UserProfile       string
	UserSID           string
	StartNow          bool
	HooksPathOverride string
}

// UninstallOptions configures uninstallation of Antigravity Watchdog.
type UninstallOptions struct {
	InstallDir        string
	DataDir           string
	UserProfile       string
	UserSID           string
	HooksPathOverride string
	RemoveData        bool
}

type installDeps struct {
	resolveTargetUser  func(overrideProfile, overrideSID string) (string, string, error)
	applyACLs          func(dataDir, userSID string) error
	stopService        func(name string) error
	registerService    func(name, exePath string, cfg mgr.Config, startNow bool, args ...string) error
	unregisterService  func(name string) error
	registerTrayTask   func(taskName, exePath, user string) error
	unregisterTrayTask func(taskName string) error
}

func defaultInstallDeps() installDeps {
	return installDeps{
		resolveTargetUser:  ResolveTargetUser,
		applyACLs:          EnsureProgramDataACLs,
		stopService:        stopWindowsService,
		registerService:    registerWindowsService,
		unregisterService:  unregisterWindowsService,
		registerTrayTask:   registerTrayScheduledTask,
		unregisterTrayTask: unregisterTrayScheduledTask,
	}
}

func normalizeInstallOptions(opts InstallOptions) InstallOptions {
	if strings.TrimSpace(opts.InstallDir) == "" {
		if strings.TrimSpace(opts.WatchdogExePath) != "" {
			opts.InstallDir = filepath.Dir(opts.WatchdogExePath)
		} else {
			opts.InstallDir = DefaultInstallDir
		}
	}
	if strings.TrimSpace(opts.DataDir) == "" {
		opts.DataDir = DefaultDataDir
	}
	if strings.TrimSpace(opts.WatchdogExePath) == "" {
		opts.WatchdogExePath = filepath.Join(opts.InstallDir, "ag-watchdog.exe")
	}
	if strings.TrimSpace(opts.HookExePath) == "" {
		opts.HookExePath = filepath.Join(opts.InstallDir, "ag-hook.exe")
	}
	return opts
}

func normalizeUninstallOptions(opts UninstallOptions) UninstallOptions {
	if strings.TrimSpace(opts.InstallDir) == "" {
		opts.InstallDir = DefaultInstallDir
	}
	if strings.TrimSpace(opts.DataDir) == "" {
		opts.DataDir = DefaultDataDir
	}
	return opts
}

// Install resolves the target user, initializes config.json and state.json,
// enforces ProgramData ACLs, merges hooks.json, registers the AntigravityWatchdog
// Windows service, and creates the AntigravityWatchdogTray logon task.
func Install(opts InstallOptions) error {
	return installWithDeps(opts, defaultInstallDeps())
}

func installWithDeps(opts InstallOptions, deps installDeps) error {
	opts = normalizeInstallOptions(opts)

	resolveUser := deps.resolveTargetUser
	if resolveUser == nil {
		resolveUser = ResolveTargetUser
	}
	profile, sid, err := resolveUser(opts.UserProfile, opts.UserSID)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(opts.DataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir %q: %w", opts.DataDir, err)
	}

	cfgPath := filepath.Join(opts.DataDir, "config.json")
	cfg := config.Default(profile, sid)
	if existingCfg, err := config.Load(cfgPath); err == nil {
		existingCfg.UserProfile = profile
		existingCfg.UserSID = sid
		existingCfg.GeminiRoot = filepath.Join(profile, ".gemini")
		// Migrate untouched v1.0.0 repeat-tool defaults (3/60s warn, 5/120s ask) to 0 warn / 10 in 300s ask.
		if existingCfg.BehaviorGuard.RepeatToolWarnCount == 3 &&
			existingCfg.BehaviorGuard.RepeatToolWarnWindowSec == 60 &&
			existingCfg.BehaviorGuard.RepeatToolAskCount == 5 &&
			existingCfg.BehaviorGuard.RepeatToolAskWindowSec == 120 {
			existingCfg.BehaviorGuard.RepeatToolWarnCount = 0
			existingCfg.BehaviorGuard.RepeatToolAskCount = 10
			existingCfg.BehaviorGuard.RepeatToolAskWindowSec = 300
		}
		cfg = existingCfg
	}
	if err := config.SaveAtomic(cfgPath, cfg); err != nil {
		return fmt.Errorf("save config.json: %w", err)
	}

	statePath := filepath.Join(opts.DataDir, "state.json")
	if _, err := os.Stat(statePath); errors.Is(err, os.ErrNotExist) {
		if err := state.SaveAtomic(statePath, state.Default()); err != nil {
			return fmt.Errorf("save initial state.json: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("stat state.json: %w", err)
	}

	if opts.StageBinaries {
		srcWatchdog := strings.TrimSpace(opts.SourceWatchdogExe)
		srcHook := strings.TrimSpace(opts.SourceHookExe)
		if srcWatchdog == "" || srcHook == "" {
			return errors.New("SourceWatchdogExe and SourceHookExe are required when StageBinaries is enabled")
		}
		needStop := !pathsEqualCaseInsensitive(srcWatchdog, opts.WatchdogExePath) ||
			!pathsEqualCaseInsensitive(srcHook, opts.HookExePath)
		if needStop {
			stopFn := deps.stopService
			if stopFn == nil {
				stopFn = stopWindowsService
			}
			if err := stopFn(ServiceName); err != nil {
				return fmt.Errorf("stop existing service before staging binaries: %w", err)
			}
		}
		if err := stageExecutable(srcWatchdog, opts.WatchdogExePath); err != nil {
			return fmt.Errorf("stage ag-watchdog.exe: %w", err)
		}
		if err := stageExecutable(srcHook, opts.HookExePath); err != nil {
			return fmt.Errorf("stage ag-hook.exe: %w", err)
		}
	}

	if err := deps.applyACLs(opts.DataDir, sid); err != nil {
		return err
	}

	hooksPath := strings.TrimSpace(opts.HooksPathOverride)
	if hooksPath == "" {
		hooksPath = filepath.Join(profile, ".gemini", "config", "hooks.json")
	}
	if err := MergeHooksFile(hooksPath, opts.HookExePath); err != nil {
		return err
	}

	svcCfg := mgr.Config{
		ServiceType:    windows.SERVICE_WIN32_OWN_PROCESS,
		StartType:      mgr.StartAutomatic,
		ErrorControl:   mgr.ErrorNormal,
		BinaryPathName: syscall.EscapeArg(opts.WatchdogExePath) + " service",
		DisplayName:    ServiceDisplayName,
		Description:    ServiceDescription,
	}
	if err := deps.registerService(ServiceName, opts.WatchdogExePath, svcCfg, opts.StartNow, "service"); err != nil {
		return err
	}

	if err := deps.registerTrayTask(TrayTaskName, opts.WatchdogExePath, sid); err != nil {
		return err
	}

	return nil
}

// Uninstall stops and deletes the AntigravityWatchdog service, removes the
// AntigravityWatchdogTray scheduled task, and removes only the watchdog entry
// from hooks.json.
func Uninstall(opts UninstallOptions) error {
	return uninstallWithDeps(opts, defaultInstallDeps())
}

func uninstallWithDeps(opts UninstallOptions, deps installDeps) error {
	opts = normalizeUninstallOptions(opts)

	var errs []error
	if err := deps.unregisterService(ServiceName); err != nil {
		errs = append(errs, err)
	}
	if err := deps.unregisterTrayTask(TrayTaskName); err != nil {
		errs = append(errs, err)
	}

	resolveUser := deps.resolveTargetUser
	if resolveUser == nil {
		resolveUser = ResolveTargetUser
	}

	hooksPath := strings.TrimSpace(opts.HooksPathOverride)
	if hooksPath == "" {
		hasExplicitTarget := strings.TrimSpace(opts.UserProfile) != "" || strings.TrimSpace(opts.UserSID) != ""
		if !hasExplicitTarget {
			hooksPath = resolveHooksPathFromConfig(opts.DataDir)
		}
		if hooksPath == "" {
			if profile, _, err := resolveUser(opts.UserProfile, opts.UserSID); err == nil {
				hooksPath = filepath.Join(profile, ".gemini", "config", "hooks.json")
			} else if strings.TrimSpace(opts.UserProfile) != "" {
				cleanProfile := filepath.Clean(opts.UserProfile)
				if info, statErr := os.Stat(filepath.Join(cleanProfile, ".gemini")); statErr == nil && info.IsDir() {
					hooksPath = filepath.Join(cleanProfile, ".gemini", "config", "hooks.json")
				}
			}
		}
		if hooksPath == "" {
			hooksPath = resolveHooksPathFromConfig(opts.DataDir)
		}
	}
	if hooksPath != "" {
		if err := RemoveHooksFile(hooksPath); err != nil {
			errs = append(errs, err)
		}
	}

	if opts.RemoveData && strings.TrimSpace(opts.DataDir) != "" {
		if err := os.RemoveAll(opts.DataDir); err != nil {
			errs = append(errs, fmt.Errorf("remove data dir %q: %w", opts.DataDir, err))
		}
	}

	return errors.Join(errs...)
}

func resolveHooksPathFromConfig(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return ""
	}
	cfg, err := config.Load(filepath.Join(dataDir, "config.json"))
	if err != nil {
		return ""
	}
	geminiRoot := strings.TrimSpace(cfg.GeminiRoot)
	if geminiRoot == "" && strings.TrimSpace(cfg.UserProfile) != "" {
		geminiRoot = filepath.Join(filepath.Clean(cfg.UserProfile), ".gemini")
	}
	if geminiRoot == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(geminiRoot), "config", "hooks.json")
}

func registerWindowsService(name, exePath string, cfg mgr.Config, startNow bool, args ...string) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect to Windows SCM: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(name)
	if err == nil {
		defer s.Close()
		if err := s.UpdateConfig(cfg); err != nil {
			return fmt.Errorf("update service %q config: %w", name, err)
		}
	} else {
		s, err = m.CreateService(name, exePath, cfg, args...)
		if err != nil {
			return fmt.Errorf("create service %q: %w", name, err)
		}
		defer s.Close()
	}

	if startNow {
		status, qErr := s.Query()
		if qErr != nil || status.State != svc.Running {
			if err := s.Start(); err != nil {
				return fmt.Errorf("start service %q: %w", name, err)
			}
		}
	}
	return nil
}

func pathsEqualCaseInsensitive(a, b string) bool {
	absA, errA := filepath.Abs(strings.TrimSpace(a))
	absB, errB := filepath.Abs(strings.TrimSpace(b))
	if errA != nil {
		absA = filepath.Clean(strings.TrimSpace(a))
	}
	if errB != nil {
		absB = filepath.Clean(strings.TrimSpace(b))
	}
	return strings.EqualFold(absA, absB)
}

func stageExecutable(src, dst string) error {
	if pathsEqualCaseInsensitive(src, dst) {
		return nil
	}
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("stat source executable %q: %w", src, err)
	}
	if info.IsDir() {
		return fmt.Errorf("source executable %q is a directory", src)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read source executable %q: %w", src, err)
	}
	return writeFileAtomic(dst, data)
}

func stopWindowsService(name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect to Windows SCM: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(name)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return nil
		}
		return fmt.Errorf("open service %q: %w", name, err)
	}
	defer s.Close()

	stopServiceWait(s)
	return nil
}

func stopServiceWait(s *mgr.Service) {
	status, err := s.Query()
	if err != nil || status.State == svc.Stopped {
		return
	}
	_, _ = s.Control(svc.Stop)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st, qErr := s.Query()
		if qErr != nil || st.State == svc.Stopped {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func unregisterWindowsService(name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect to Windows SCM: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(name)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return nil
		}
		return fmt.Errorf("open service %q: %w", name, err)
	}
	defer s.Close()

	stopServiceWait(s)

	if err := s.Delete(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		return fmt.Errorf("delete service %q: %w", name, err)
	}
	return nil
}

type commandRunner func(name string, args ...string) ([]byte, error)

func execCommandRunner(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

// BuildTrayTaskXML constructs a UTF-16LE (with BOM) Task Scheduler XML definition
// binding an InteractiveToken logon trigger to userSID.
func BuildTrayTaskXML(exePath, userSID string) ([]byte, error) {
	cleanExe := strings.Trim(strings.TrimSpace(exePath), `"`)
	if cleanExe == "" {
		return nil, errors.New("tray executable path must not be empty")
	}
	parsedSID, err := windows.StringToSid(strings.TrimSpace(userSID))
	if err != nil {
		return nil, fmt.Errorf("invalid user SID %q for tray task: %w", userSID, err)
	}
	sidStr := parsedSID.String()

	escapedSID, err := xmlEscapeString(sidStr)
	if err != nil {
		return nil, err
	}
	escapedExe, err := xmlEscapeString(cleanExe)
	if err != nil {
		return nil, err
	}

	xmlDoc := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
      <UserId>%s</UserId>
    </LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>%s</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Enabled>true</Enabled>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>
      <Arguments>tray</Arguments>
    </Exec>
  </Actions>
</Task>
`, escapedSID, escapedSID, escapedExe)

	return encodeUTF16LEWithBOM(xmlDoc), nil
}

func xmlEscapeString(s string) (string, error) {
	var buf bytes.Buffer
	if err := xml.EscapeText(&buf, []byte(s)); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func encodeUTF16LEWithBOM(s string) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 2+len(units)*2)
	out[0] = 0xFF
	out[1] = 0xFE
	for i, u := range units {
		binary.LittleEndian.PutUint16(out[2+i*2:], u)
	}
	return out
}

func registerTrayScheduledTask(taskName, exePath, userSID string) error {
	return registerTrayScheduledTaskWithRunner(taskName, exePath, userSID, execCommandRunner)
}

func registerTrayScheduledTaskWithRunner(taskName, exePath, userSID string, run commandRunner) error {
	xmlBytes, err := BuildTrayTaskXML(exePath, userSID)
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp("", "ag-watchdog-tray-*.xml")
	if err != nil {
		return fmt.Errorf("create temp task XML: %w", err)
	}
	xmlPath := tmpFile.Name()
	defer os.Remove(xmlPath)

	if _, err := tmpFile.Write(xmlBytes); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp task XML: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp task XML: %w", err)
	}

	out, err := run("schtasks.exe", "/Create", "/F", "/TN", taskName, "/XML", xmlPath)
	if err != nil {
		return fmt.Errorf("register scheduled task %q: %w (%s)", taskName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func unregisterTrayScheduledTask(taskName string) error {
	return unregisterTrayScheduledTaskWithRunner(taskName, execCommandRunner)
}

func unregisterTrayScheduledTaskWithRunner(taskName string, run commandRunner) error {
	out, err := run("schtasks.exe", "/Delete", "/F", "/TN", taskName)
	if err == nil {
		return nil
	}
	if isSchtasksNotFoundError(out) {
		return nil
	}
	return fmt.Errorf("delete scheduled task %q: %w (%s)", taskName, err, strings.TrimSpace(string(out)))
}

func isSchtasksNotFoundError(out []byte) bool {
	msg := strings.ToLower(string(out))
	for _, marker := range []string{
		"cannot find the file specified",
		"does not exist",
		"not found",
		"找不到指定的文件",
		"不存在",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}
