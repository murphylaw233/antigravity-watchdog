//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/install"
	"github.com/murphylaw233/antigravity-watchdog/internal/ipc"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
	"github.com/murphylaw233/antigravity-watchdog/internal/ui"
	"github.com/murphylaw233/antigravity-watchdog/internal/wfp"
	"golang.org/x/sys/windows"
)

func main() {
	if err := runCLI(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func runCLI(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return errors.New("missing subcommand")
	}

	subcmd := strings.TrimSpace(args[0])
	switch subcmd {
	case "-h", "--help", "help":
		printUsage(stdout)
		return nil
	case "service":
		return cmdService(args[1:], stdout, stderr)
	case "tray":
		return cmdTray(args[1:], stdout, stderr)
	case "run":
		return cmdRun(args[1:], stdout, stderr)
	case "install":
		return cmdInstall(args[1:], stdout, stderr)
	case "uninstall":
		return cmdUninstall(args[1:], stdout, stderr)
	case "status":
		return cmdStatus(args[1:], stdout, stderr)
	case "trip":
		return cmdTrip(args[1:], stdout, stderr)
	case "unlock":
		return cmdUnlock(args[1:], stdout, stderr)
	case "behavior":
		return cmdBehavior(args[1:], stdout, stderr)
	case "verify-wfp":
		return cmdVerifyWFP(args[1:], stdout, stderr)
	case "_wfp-probe-target":
		return wfp.RunProbeTargetMain()
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", subcmd)
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `Usage: ag-watchdog <subcommand> [flags]

Subcommands:
  service            Run headless Windows Service host (Session 0)
  tray               Run user-session system tray UI and upstream probe
  run                Run combined standalone service + tray UI (elevated)
  install            Install service, logon tray task, ProgramData ACLs, and hooks.json
  uninstall          Remove service, logon tray task, and hooks.json entry
  status             Show current Watchdog state (IPC with state.json fallback)
  trip               Trigger immediate manual emergency stop (Stage 1 + Stage 2 WFP)
  unlock             Unlock global TRIPPED latch or resume a single paused conversation
  behavior           Enable, disable, or inspect Domain C single-conversation guardrails (on|off|status)
  verify-wfp         Run safe self-test verifying dynamic WFP + SetTcpEntry isolation
  _wfp-probe-target  Internal disposable probe target used by verify-wfp`)
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func parseFlags(fs *flag.FlagSet, args []string) (bool, error) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, nil
		}
		return false, err
	}
	if fs.NArg() > 0 {
		return false, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	return false, nil
}

func loadRuntimeConfig(configPath, dataDir string, allowDefault bool) (config.Config, error) {
	trimmedCfg := strings.TrimSpace(configPath)
	resolvedDir := resolveDataDir(dataDir)
	if trimmedCfg != "" {
		return config.Load(trimmedCfg)
	}

	defaultPath := filepath.Join(resolvedDir, "config.json")
	cfg, err := config.Load(defaultPath)
	if err == nil {
		return cfg, nil
	}
	if !isFileNotExist(err) {
		return config.Config{}, err
	}
	if !allowDefault {
		return config.Config{}, fmt.Errorf("config file %q not found; run 'ag-watchdog install' or pass --config", defaultPath)
	}

	profile, sid := detectBestEffortUser()
	return config.Default(profile, sid), nil
}

func detectBestEffortUser() (string, string) {
	if profile, sid, err := install.ResolveTargetUser("", ""); err == nil {
		return profile, sid
	}
	profile, _ := os.UserHomeDir()
	var sid string
	if tu, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil && tu != nil && tu.User.Sid != nil {
		sid = tu.User.Sid.String()
	}
	return profile, sid
}

func resolveDataDir(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ui.DefaultDataDir
	}
	return trimmed
}

func resolvePipeName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ipc.PipeName
	}
	return trimmed
}

func isFileNotExist(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, windows.ERROR_FILE_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_PATH_NOT_FOUND)
}

func cmdService(args []string, _ io.Writer, stderr io.Writer) error {
	fs := newFlagSet("service", stderr)
	cfgPath := fs.String("config", "", "Path to config.json")
	dataDir := fs.String("data-dir", ui.DefaultDataDir, "Watchdog data directory")
	pipeName := fs.String("pipe", ipc.PipeName, "Named pipe path")
	helpShown, err := parseFlags(fs, args)
	if err != nil || helpShown {
		return err
	}

	resolvedDir := resolveDataDir(*dataDir)
	cfg, err := loadRuntimeConfig(*cfgPath, resolvedDir, false)
	if err != nil {
		return err
	}
	resolvedPipe := resolvePipeName(*pipeName)
	if resolvedDir == ui.DefaultDataDir && resolvedPipe == ipc.PipeName {
		return ui.RunService(cfg)
	}
	return ui.RunServiceWithOptions(cfg, resolvedDir, resolvedPipe)
}

func cmdTray(args []string, _ io.Writer, stderr io.Writer) error {
	fs := newFlagSet("tray", stderr)
	cfgPath := fs.String("config", "", "Path to config.json")
	dataDir := fs.String("data-dir", ui.DefaultDataDir, "Watchdog data directory")
	pipeName := fs.String("pipe", ipc.PipeName, "Named pipe path")
	helpShown, err := parseFlags(fs, args)
	if err != nil || helpShown {
		return err
	}

	resolvedDir := resolveDataDir(*dataDir)
	cfg, err := loadRuntimeConfig(*cfgPath, resolvedDir, true)
	if err != nil {
		return err
	}
	resolvedPipe := resolvePipeName(*pipeName)
	if resolvedDir == ui.DefaultDataDir && resolvedPipe == ipc.PipeName {
		return ui.RunTray(cfg)
	}
	return ui.RunTrayWithOptions(cfg, resolvedDir, resolvedPipe)
}

func cmdRun(args []string, _ io.Writer, stderr io.Writer) error {
	fs := newFlagSet("run", stderr)
	cfgPath := fs.String("config", "", "Path to config.json")
	dataDir := fs.String("data-dir", ui.DefaultDataDir, "Watchdog data directory")
	pipeName := fs.String("pipe", ipc.PipeName, "Named pipe path")
	helpShown, err := parseFlags(fs, args)
	if err != nil || helpShown {
		return err
	}

	resolvedDir := resolveDataDir(*dataDir)
	cfg, err := loadRuntimeConfig(*cfgPath, resolvedDir, true)
	if err != nil {
		return err
	}
	resolvedPipe := resolvePipeName(*pipeName)
	if resolvedDir == ui.DefaultDataDir && resolvedPipe == ipc.PipeName {
		return ui.RunStandalone(cfg)
	}
	return ui.RunStandaloneWithOptions(cfg, resolvedDir, resolvedPipe)
}

func cmdInstall(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("install", stderr)
	installDir := fs.String("install-dir", "", "Installation directory containing ag-watchdog.exe and ag-hook.exe")
	dataDir := fs.String("data-dir", ui.DefaultDataDir, "Watchdog ProgramData directory")
	watchdogExe := fs.String("watchdog-exe", "", "Override path to ag-watchdog.exe")
	hookExe := fs.String("hook-exe", "", "Override path to ag-hook.exe")
	userProfile := fs.String("user-profile", "", "Target user profile directory (e.g. C:\\Users\\name)")
	userSID := fs.String("user-sid", "", "Target user Windows SID")
	hooksPath := fs.String("hooks-path", "", "Override path to hooks.json")
	startNow := fs.Bool("start", true, "Start Windows service immediately after installation")
	noCopy := fs.Bool("no-copy", false, "Do not copy ag-watchdog.exe and ag-hook.exe into InstallDir; run in place")
	helpShown, err := parseFlags(fs, args)
	if err != nil || helpShown {
		return err
	}

	resolvedInstallDir := strings.TrimSpace(*installDir)
	resolvedWatchdog := strings.TrimSpace(*watchdogExe)
	resolvedHook := strings.TrimSpace(*hookExe)
	stageBinaries := false
	srcWatchdog := ""
	srcHook := ""

	if !*noCopy && resolvedWatchdog == "" && resolvedHook == "" {
		if exe, exeErr := os.Executable(); exeErr == nil {
			siblingHook := filepath.Join(filepath.Dir(exe), "ag-hook.exe")
			if _, hookErr := os.Stat(siblingHook); hookErr == nil {
				stageBinaries = true
				srcWatchdog = exe
				srcHook = siblingHook
			}
		}
	}

	if !stageBinaries && resolvedInstallDir == "" && resolvedWatchdog == "" && resolvedHook == "" {
		defaultWatchdog := filepath.Join(install.DefaultInstallDir, "ag-watchdog.exe")
		if _, statErr := os.Stat(defaultWatchdog); statErr != nil {
			if exe, exeErr := os.Executable(); exeErr == nil {
				exeDir := filepath.Dir(exe)
				if _, hookErr := os.Stat(filepath.Join(exeDir, "ag-hook.exe")); hookErr == nil {
					resolvedInstallDir = exeDir
				}
			}
		}
	}

	opts := install.InstallOptions{
		InstallDir:        resolvedInstallDir,
		DataDir:           resolveDataDir(*dataDir),
		WatchdogExePath:   resolvedWatchdog,
		HookExePath:       resolvedHook,
		StageBinaries:     stageBinaries,
		SourceWatchdogExe: srcWatchdog,
		SourceHookExe:     srcHook,
		UserProfile:       strings.TrimSpace(*userProfile),
		UserSID:           strings.TrimSpace(*userSID),
		StartNow:          *startNow,
		HooksPathOverride: strings.TrimSpace(*hooksPath),
	}
	if err := install.Install(opts); err != nil {
		return err
	}

	effectiveInstallDir := opts.InstallDir
	if effectiveInstallDir == "" {
		effectiveInstallDir = install.DefaultInstallDir
	}
	_, _ = fmt.Fprintf(stdout, "Installed %s\n", install.ServiceName)
	_, _ = fmt.Fprintf(stdout, "  InstallDir:     %s\n", effectiveInstallDir)
	_, _ = fmt.Fprintf(stdout, "  DataDir:        %s\n", opts.DataDir)
	_, _ = fmt.Fprintf(stdout, "  TrayTask:       %s\n", install.TrayTaskName)
	_, _ = fmt.Fprintf(stdout, "  StagedBinaries: %v\n", opts.StageBinaries)
	_, _ = fmt.Fprintf(stdout, "  Started:        %v\n", opts.StartNow)
	return nil
}

func cmdUninstall(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("uninstall", stderr)
	installDir := fs.String("install-dir", "", "Installation directory")
	dataDir := fs.String("data-dir", ui.DefaultDataDir, "Watchdog ProgramData directory")
	userProfile := fs.String("user-profile", "", "Target user profile directory")
	userSID := fs.String("user-sid", "", "Target user Windows SID")
	hooksPath := fs.String("hooks-path", "", "Override path to hooks.json")
	removeData := fs.Bool("remove-data", false, "Delete DataDir (state, logs, incidents, config)")
	helpShown, err := parseFlags(fs, args)
	if err != nil || helpShown {
		return err
	}

	opts := install.UninstallOptions{
		InstallDir:        strings.TrimSpace(*installDir),
		DataDir:           resolveDataDir(*dataDir),
		UserProfile:       strings.TrimSpace(*userProfile),
		UserSID:           strings.TrimSpace(*userSID),
		HooksPathOverride: strings.TrimSpace(*hooksPath),
		RemoveData:        *removeData,
	}
	if err := install.Uninstall(opts); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(stdout, "Uninstalled %s (remove-data=%v)\n", install.ServiceName, *removeData)
	return nil
}

type statusJSONOutput struct {
	Source          string       `json:"source"`
	ServiceOnline   bool         `json:"service_online"`
	StateFileExists bool         `json:"state_file_exists"`
	State           *state.State `json:"state,omitempty"`
}

func cmdStatus(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("status", stderr)
	dataDir := fs.String("data-dir", ui.DefaultDataDir, "Watchdog data directory")
	pipeName := fs.String("pipe", ipc.PipeName, "Named pipe path")
	asJSON := fs.Bool("json", false, "Print status as JSON")
	helpShown, err := parseFlags(fs, args)
	if err != nil || helpShown {
		return err
	}

	resolvedDir := resolveDataDir(*dataDir)
	resolvedPipe := resolvePipeName(*pipeName)
	statePath := filepath.Join(resolvedDir, "state.json")

	reply, ipcErr := ipc.Call(resolvedPipe, ipc.Message{Op: ipc.OpStatus}, 500*time.Millisecond)
	if ipcErr == nil && reply.OK && reply.State != nil {
		if *asJSON {
			return writeJSON(stdout, statusJSONOutput{
				Source:          "ipc",
				ServiceOnline:   true,
				StateFileExists: fileExists(statePath),
				State:           reply.State,
			})
		}
		printHumanStatus(stdout, "ipc (online)", true, *reply.State)
		return nil
	}

	st, loadErr := state.Load(statePath)
	if loadErr != nil {
		if isFileNotExist(loadErr) {
			if *asJSON {
				def := state.Default()
				return writeJSON(stdout, statusJSONOutput{
					Source:          "uninitialized",
					ServiceOnline:   false,
					StateFileExists: false,
					State:           &def,
				})
			}
			_, _ = fmt.Fprintf(stdout, "Service:      offline (pipe unreachable)\n")
			_, _ = fmt.Fprintf(stdout, "StateFile:    not found (%s)\n", statePath)
			_, _ = fmt.Fprintf(stdout, "GlobalState:  UNINITIALIZED\n")
			return nil
		}
		return fmt.Errorf("service offline (%v) and failed to read %q: %w", ipcErr, statePath, loadErr)
	}

	if *asJSON {
		return writeJSON(stdout, statusJSONOutput{
			Source:          "state.json",
			ServiceOnline:   false,
			StateFileExists: true,
			State:           &st,
		})
	}
	printHumanStatus(stdout, "state.json (service offline)", false, st)
	return nil
}

func printHumanStatus(w io.Writer, source string, online bool, st state.State) {
	_, _ = fmt.Fprintf(w, "Source:       %s (online=%v)\n", source, online)
	_, _ = fmt.Fprintf(w, "GlobalState:  %s\n", st.GlobalState)
	_, _ = fmt.Fprintf(w, "WFPGate:      %v\n", st.WFPGateActive)
	bgState := "disabled"
	if st.BehaviorGuardActive {
		bgState = "enabled"
	}
	_, _ = fmt.Fprintf(w, "BehaviorGuard: %s\n", bgState)
	if st.TripID != "" || st.TripCategory != "" || st.TripReason != "" {
		_, _ = fmt.Fprintf(w, "Trip:         id=%s category=%s reason=%q at=%s\n", st.TripID, st.TripCategory, st.TripReason, st.TrippedAt)
	}
	_, _ = fmt.Fprintf(w, "InFlight:     %d\n", len(st.InFlightConversations))
	if len(st.InFlightConversations) > 0 {
		ids := make([]string, 0, len(st.InFlightConversations))
		for id := range st.InFlightConversations {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			inf := st.InFlightConversations[id]
			if inf.Label != "" {
				_, _ = fmt.Fprintf(w, "  - %s %s (started=%s)\n", id, inf.Label, inf.StartedAt)
			} else {
				_, _ = fmt.Fprintf(w, "  - %s (started=%s)\n", id, inf.StartedAt)
			}
		}
	}
	_, _ = fmt.Fprintf(w, "Paused:       %d\n", len(st.PausedConversations))
	if len(st.PausedConversations) > 0 {
		ids := make([]string, 0, len(st.PausedConversations))
		for id := range st.PausedConversations {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			p := st.PausedConversations[id]
			if p.Label != "" {
				_, _ = fmt.Fprintf(w, "  - %s %s (reason=%s paused_at=%s)\n", id, p.Label, p.Reason, p.PausedAt)
			} else {
				_, _ = fmt.Fprintf(w, "  - %s (reason=%s paused_at=%s)\n", id, p.Reason, p.PausedAt)
			}
		}
	}
	if st.AlertPreferences.MuteBehaviorAlerts ||
		len(st.AlertPreferences.IgnoredTools) > 0 ||
		len(st.AlertPreferences.IgnoredConversations) > 0 {
		_, _ = fmt.Fprintf(w, "AlertPrefs:   mute=%v ignored_tools=%v ignored_convs=%d\n",
			st.AlertPreferences.MuteBehaviorAlerts,
			st.AlertPreferences.IgnoredTools,
			len(st.AlertPreferences.IgnoredConversations),
		)
	}
	_, _ = fmt.Fprintf(w, "RecentFaults: %d\n", len(st.RecentFaults))
	_, _ = fmt.Fprintf(w, "UpdatedAt:    %s\n", st.UpdatedAt)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func cmdTrip(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("trip", stderr)
	reason := fs.String("reason", "manual emergency stop", "Reason recorded on emergency trip")
	pipeName := fs.String("pipe", ipc.PipeName, "Named pipe path")
	helpShown, err := parseFlags(fs, args)
	if err != nil || helpShown {
		return err
	}

	reply, err := ipc.Call(resolvePipeName(*pipeName), ipc.Message{
		Op:     ipc.OpTrip,
		Reason: strings.TrimSpace(*reason),
	}, 2*time.Second)
	if err != nil {
		return fmt.Errorf("trip IPC call failed: %w", err)
	}
	if !reply.OK {
		return fmt.Errorf("trip rejected: %s", reply.Error)
	}

	wfpActive := false
	globalState := state.StateTripped
	if reply.State != nil {
		wfpActive = reply.State.WFPGateActive
		globalState = reply.State.GlobalState
	}
	_, _ = fmt.Fprintf(stdout, "Tripped: state=%s trip_id=%s wfp_gate=%v reason=%q\n", globalState, reply.TripID, wfpActive, reply.Reason)
	return nil
}

func cmdUnlock(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("unlock", stderr)
	convID := fs.String("conv-id", "", "Resume only the specified paused conversation ID")
	grantExtra := fs.Bool("grant-extra", true, "Grant extra budget when resuming --conv-id")
	reason := fs.String("reason", "cli-unlock", "Unlock actor / audit reason")
	pipeName := fs.String("pipe", ipc.PipeName, "Named pipe path")
	helpShown, err := parseFlags(fs, args)
	if err != nil || helpShown {
		return err
	}

	resolvedPipe := resolvePipeName(*pipeName)
	trimmedConv := strings.TrimSpace(*convID)
	if trimmedConv != "" {
		reply, err := ipc.Call(resolvedPipe, ipc.Message{
			Op:               ipc.OpResumeConversation,
			ConversationID:   trimmedConv,
			GrantExtraBudget: *grantExtra,
		}, 2*time.Second)
		if err != nil {
			return fmt.Errorf("resume conversation IPC call failed: %w", err)
		}
		if !reply.OK {
			return fmt.Errorf("resume conversation rejected: %s", reply.Error)
		}
		_, _ = fmt.Fprintf(stdout, "Resumed conversation %q (grant_extra=%v)\n", trimmedConv, *grantExtra)
		return nil
	}

	reply, err := ipc.Call(resolvedPipe, ipc.Message{
		Op:     ipc.OpUnlock,
		Reason: strings.TrimSpace(*reason),
	}, 2*time.Second)
	if err != nil {
		return fmt.Errorf("unlock IPC call failed: %w", err)
	}
	if !reply.OK {
		return fmt.Errorf("unlock rejected: %s", reply.Error)
	}

	globalState := state.StateNormal
	if reply.State != nil {
		globalState = reply.State.GlobalState
	}
	_, _ = fmt.Fprintf(stdout, "Unlocked: state=%s\n", globalState)
	return nil
}

func cmdBehavior(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("behavior", stderr)
	dataDir := fs.String("data-dir", ui.DefaultDataDir, "Watchdog data directory")
	pipeName := fs.String("pipe", ipc.PipeName, "Named pipe path")

	var action string
	parseArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action = strings.ToLower(strings.TrimSpace(args[0]))
		parseArgs = args[1:]
	}
	if err := fs.Parse(parseArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if action == "" {
		if fs.NArg() == 1 {
			action = strings.ToLower(strings.TrimSpace(fs.Arg(0)))
		} else if fs.NArg() > 1 {
			return fmt.Errorf("unexpected positional arguments: %v (usage: ag-watchdog behavior <on|off|status>)", fs.Args())
		}
	} else if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	resolvedPipe := resolvePipeName(*pipeName)
	switch action {
	case "", "status":
		reply, ipcErr := ipc.Call(resolvedPipe, ipc.Message{Op: ipc.OpStatus}, 500*time.Millisecond)
		var active bool
		var src string
		if ipcErr == nil && reply.OK && reply.State != nil {
			active = reply.State.BehaviorGuardActive
			src = "ipc (online)"
		} else {
			statePath := filepath.Join(resolveDataDir(*dataDir), "state.json")
			st, loadErr := state.Load(statePath)
			if loadErr != nil {
				return fmt.Errorf("behavior status unavailable (service offline: %v; state.json: %v)", ipcErr, loadErr)
			}
			active = st.BehaviorGuardActive
			src = "state.json (service offline)"
		}
		label := "disabled"
		if active {
			label = "enabled"
		}
		_, _ = fmt.Fprintf(stdout, "BehaviorGuard: %s (source=%s)\n", label, src)
		return nil

	case "on", "enable", "true":
		reply, err := ipc.Call(resolvedPipe, ipc.Message{
			Op: ipc.OpUpdateAlertPrefs,
			AlertPref: &ipc.AlertPrefUpdate{
				Action:  "set_behavior_guard",
				Enabled: true,
			},
		}, 2*time.Second)
		if err != nil {
			return fmt.Errorf("behavior on IPC call failed: %w", err)
		}
		if !reply.OK {
			return fmt.Errorf("behavior on rejected: %s", reply.Error)
		}
		_, _ = fmt.Fprintln(stdout, "BehaviorGuard: enabled")
		return nil

	case "off", "disable", "false":
		reply, err := ipc.Call(resolvedPipe, ipc.Message{
			Op: ipc.OpUpdateAlertPrefs,
			AlertPref: &ipc.AlertPrefUpdate{
				Action:  "set_behavior_guard",
				Enabled: false,
			},
		}, 2*time.Second)
		if err != nil {
			return fmt.Errorf("behavior off IPC call failed: %w", err)
		}
		if !reply.OK {
			return fmt.Errorf("behavior off rejected: %s", reply.Error)
		}
		_, _ = fmt.Fprintln(stdout, "BehaviorGuard: disabled")
		return nil

	default:
		return fmt.Errorf("unknown behavior action %q (expected on, off, or status)", action)
	}
}

func cmdVerifyWFP(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("verify-wfp", stderr)
	exePath := fs.String("exe", "", "Path to ag-watchdog.exe (defaults to current executable)")
	helpShown, err := parseFlags(fs, args)
	if err != nil || helpShown {
		return err
	}

	targetExe := strings.TrimSpace(*exePath)
	if targetExe == "" {
		targetExe, err = os.Executable()
		if err != nil {
			return fmt.Errorf("resolve executable: %w", err)
		}
	}

	_, _ = fmt.Fprintf(stdout, "Running safe WFP self-test using disposable _wfp-probe-target (%s)...\n", targetExe)
	if err := wfp.RunVerifySelfTest(targetExe); err != nil {
		return fmt.Errorf("WFP self-test failed: %w", err)
	}
	_, _ = fmt.Fprintln(stdout, "PASS: loopback preserved, active non-loopback TCP severed, new outbound blocked, and BFE rules auto-cleared within 1s.")
	return nil
}
