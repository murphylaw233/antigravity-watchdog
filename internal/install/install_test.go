package install

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
)

func TestMergeAndRemoveHooksJSONPreservesExisting(t *testing.T) {
	t.Parallel()

	existing := []byte(`{
  "other-plugin": {
    "enabled": true,
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {
            "type": "command",
            "command": "echo existing",
            "timeout": 5
          }
        ]
      }
    ]
  },
  "numeric-setting": 42
}
`)
	hookExe := `C:\Program Files\AntigravityWatchdog\ag-hook.exe`

	merged, err := MergeHooksJSON(existing, hookExe)
	if err != nil {
		t.Fatalf("MergeHooksJSON failed: %v", err)
	}

	var root map[string]any
	if err := json.Unmarshal(merged, &root); err != nil {
		t.Fatalf("unmarshal merged hooks.json: %v", err)
	}

	if gotNum, ok := root["numeric-setting"].(float64); !ok || gotNum != 42 {
		t.Fatalf("numeric-setting not preserved: %#v", root["numeric-setting"])
	}
	otherPlugin, ok := root["other-plugin"].(map[string]any)
	if !ok {
		t.Fatalf("other-plugin missing or wrong type: %#v", root["other-plugin"])
	}
	if enabled, _ := otherPlugin["enabled"].(bool); !enabled {
		t.Fatalf("other-plugin.enabled changed: %#v", otherPlugin["enabled"])
	}

	wdBlock, ok := root["antigravity-watchdog"].(map[string]any)
	if !ok {
		t.Fatalf("antigravity-watchdog block missing: %#v", root["antigravity-watchdog"])
	}
	if enabled, _ := wdBlock["enabled"].(bool); !enabled {
		t.Fatalf("antigravity-watchdog.enabled = %#v, want true", wdBlock["enabled"])
	}
	if _, hasPostToolUse := wdBlock["PostToolUse"]; hasPostToolUse {
		t.Fatalf("antigravity-watchdog must NOT register PostToolUse")
	}

	wantCommand := `"C:\Program Files\AntigravityWatchdog\ag-hook.exe"`
	for _, ev := range []string{"SessionStart", "PreInvocation", "PostInvocation", "Stop"} {
		arr, ok := wdBlock[ev].([]any)
		if !ok || len(arr) != 1 {
			t.Fatalf("%s = %#v, want 1-element array", ev, wdBlock[ev])
		}
		item, ok := arr[0].(map[string]any)
		if !ok {
			t.Fatalf("%s[0] wrong type: %#v", ev, arr[0])
		}
		if item["type"] != "command" || item["command"] != wantCommand || item["timeout"] != float64(3) {
			t.Fatalf("%s[0] = %#v, want type=command command=%q timeout=3", ev, item, wantCommand)
		}
	}

	preToolArr, ok := wdBlock["PreToolUse"].([]any)
	if !ok || len(preToolArr) != 1 {
		t.Fatalf("PreToolUse = %#v, want 1-element array", wdBlock["PreToolUse"])
	}
	preToolEntry, ok := preToolArr[0].(map[string]any)
	if !ok || preToolEntry["matcher"] != "*" {
		t.Fatalf("PreToolUse[0] = %#v, want matcher=\"*\"", preToolArr[0])
	}
	hooksArr, ok := preToolEntry["hooks"].([]any)
	if !ok || len(hooksArr) != 1 {
		t.Fatalf("PreToolUse[0].hooks = %#v, want 1-element array", preToolEntry["hooks"])
	}
	hookItem, ok := hooksArr[0].(map[string]any)
	if !ok || hookItem["type"] != "command" || hookItem["command"] != wantCommand || hookItem["timeout"] != float64(3) {
		t.Fatalf("PreToolUse[0].hooks[0] = %#v, want type=command command=%q timeout=3", hooksArr[0], wantCommand)
	}

	// Empty input should produce valid JSON containing antigravity-watchdog.
	fromEmpty, err := MergeHooksJSON([]byte("   \n"), hookExe)
	if err != nil {
		t.Fatalf("MergeHooksJSON empty failed: %v", err)
	}
	var emptyRoot map[string]any
	if err := json.Unmarshal(fromEmpty, &emptyRoot); err != nil {
		t.Fatalf("unmarshal merged-from-empty: %v", err)
	}
	if _, ok := emptyRoot["antigravity-watchdog"]; !ok {
		t.Fatalf("merged-from-empty missing antigravity-watchdog")
	}

	// Invalid JSON must error.
	if _, err := MergeHooksJSON([]byte("[]"), hookExe); err == nil {
		t.Fatalf("expected error for JSON array root")
	}

	// RemoveHooksJSON removes only antigravity-watchdog and preserves other-plugin.
	removed, err := RemoveHooksJSON(merged)
	if err != nil {
		t.Fatalf("RemoveHooksJSON failed: %v", err)
	}
	var afterRemove map[string]any
	if err := json.Unmarshal(removed, &afterRemove); err != nil {
		t.Fatalf("unmarshal removed hooks.json: %v", err)
	}
	if _, exists := afterRemove["antigravity-watchdog"]; exists {
		t.Fatalf("antigravity-watchdog still present after RemoveHooksJSON")
	}
	if _, exists := afterRemove["other-plugin"]; !exists {
		t.Fatalf("other-plugin lost after RemoveHooksJSON")
	}
	if gotNum, ok := afterRemove["numeric-setting"].(float64); !ok || gotNum != 42 {
		t.Fatalf("numeric-setting lost after RemoveHooksJSON: %#v", afterRemove["numeric-setting"])
	}
}

func TestResolveTargetUserValidation(t *testing.T) {
	t.Parallel()

	profileMissingGemini := t.TempDir()
	_, _, err := ResolveTargetUser(profileMissingGemini, "S-1-5-21-100-200-300-1001")
	if err == nil {
		t.Fatalf("expected error when .gemini is missing")
	}
	if !strings.Contains(err.Error(), "--user-profile") || !strings.Contains(err.Error(), "--user-sid") {
		t.Fatalf("error %q should instruct user to pass --user-profile and --user-sid", err.Error())
	}

	profileWithGemini := t.TempDir()
	if err := os.MkdirAll(filepath.Join(profileWithGemini, ".gemini"), 0o755); err != nil {
		t.Fatalf("mkdir .gemini: %v", err)
	}

	const validSID = "S-1-5-21-100-200-300-1001"
	gotProfile, gotSID, err := ResolveTargetUser(profileWithGemini, validSID)
	if err != nil {
		t.Fatalf("ResolveTargetUser valid failed: %v", err)
	}
	if gotProfile != filepath.Clean(profileWithGemini) {
		t.Fatalf("got profile %q, want %q", gotProfile, filepath.Clean(profileWithGemini))
	}
	if gotSID != validSID {
		t.Fatalf("got sid %q, want %q", gotSID, validSID)
	}

	// Invalid SID should be rejected.
	if _, _, err := ResolveTargetUser(profileWithGemini, "not-a-sid"); err == nil {
		t.Fatalf("expected error for invalid SID")
	}

	// Missing SID for non-matching synthetic profile should fail clearly rather than guessing.
	if _, _, err := ResolveTargetUser(profileWithGemini, ""); err == nil {
		t.Fatalf("expected error when SID cannot be resolved for synthetic profile")
	} else if !strings.Contains(err.Error(), "--user-sid") {
		t.Fatalf("expected --user-sid guidance, got: %v", err)
	}

	// Interactive fallback helper must reject a detected profile lacking .gemini.
	_, _, err = resolveTargetUserWithDetector(func() (string, string, error) {
		return profileMissingGemini, validSID, nil
	}, "", "")
	if err == nil || !strings.Contains(err.Error(), "--user-profile") {
		t.Fatalf("expected missing .gemini error from detector, got: %v", err)
	}

	// Interactive fallback helper succeeds when detected profile has .gemini.
	detProfile, detSID, err := resolveTargetUserWithDetector(func() (string, string, error) {
		return profileWithGemini, validSID, nil
	}, "", "")
	if err != nil || detProfile != filepath.Clean(profileWithGemini) || detSID != validSID {
		t.Fatalf("detector success failed: (%q, %q, %v)", detProfile, detSID, err)
	}

	// overrideSID without overrideProfile must reject when it mismatches detectedSID and ProfileList has no entry.
	const otherSID = "S-1-5-21-100-200-300-1002"
	_, _, err = resolveTargetUserWithHooks(
		func() (string, string, error) { return profileWithGemini, validSID, nil },
		func(string) (string, error) { return "", errors.New("not in ProfileList") },
		"",
		otherSID,
	)
	if err == nil || !strings.Contains(err.Error(), "--user-profile") {
		t.Fatalf("expected --user-profile error for mismatched --user-sid, got: %v", err)
	}

	// overrideSID without overrideProfile succeeds when it matches detectedSID.
	matchedProf, matchedSID, err := resolveTargetUserWithHooks(
		func() (string, string, error) { return profileWithGemini, validSID, nil },
		func(string) (string, error) { return "", errors.New("not in ProfileList") },
		"",
		validSID,
	)
	if err != nil || matchedProf != filepath.Clean(profileWithGemini) || matchedSID != validSID {
		t.Fatalf("expected matching detectedSID to succeed, got (%q, %q, %v)", matchedProf, matchedSID, err)
	}

	// overrideSID without overrideProfile resolves via ProfileList lookup when present.
	regProfile := t.TempDir()
	if err := os.MkdirAll(filepath.Join(regProfile, ".gemini"), 0o755); err != nil {
		t.Fatalf("mkdir regProfile .gemini: %v", err)
	}
	gotRegProf, gotRegSID, err := resolveTargetUserWithHooks(
		func() (string, string, error) { return profileWithGemini, validSID, nil },
		func(s string) (string, error) {
			if s == otherSID {
				return regProfile, nil
			}
			return "", errors.New("not found")
		},
		"",
		otherSID,
	)
	if err != nil || gotRegProf != filepath.Clean(regProfile) || gotRegSID != otherSID {
		t.Fatalf("expected ProfileList lookup to resolve (%q, %q), got (%q, %q, %v)", regProfile, otherSID, gotRegProf, gotRegSID, err)
	}

	// ProfileList target lacking .gemini must still be rejected explicitly.
	_, _, err = resolveTargetUserWithHooks(
		func() (string, string, error) { return profileWithGemini, validSID, nil },
		func(string) (string, error) { return profileMissingGemini, nil },
		"",
		otherSID,
	)
	if err == nil || !strings.Contains(err.Error(), "--user-profile") {
		t.Fatalf("expected missing .gemini error from ProfileList lookup, got: %v", err)
	}
}

func TestProgramDataSDDLAndACLs(t *testing.T) {
	t.Parallel()

	if _, err := BuildProgramDataSDDL("invalid-sid"); err == nil {
		t.Fatalf("expected error for invalid SID in BuildProgramDataSDDL")
	}

	const sampleSID = "S-1-5-21-100-200-300-1001"
	sddl, err := BuildProgramDataSDDL(sampleSID)
	if err != nil {
		t.Fatalf("BuildProgramDataSDDL failed: %v", err)
	}
	for _, want := range []string{
		"D:P",
		"(A;OICI;GA;;;SY)",
		"(A;OICI;GA;;;BA)",
		"(A;OICI;GRGX;;;" + sampleSID + ")",
	} {
		if !strings.Contains(sddl, want) {
			t.Fatalf("SDDL %q missing %q", sddl, want)
		}
	}
	if strings.Contains(sddl, "GA;;;"+sampleSID) {
		t.Fatalf("SDDL %q must not grant GA to user SID", sddl)
	}

	for _, sddlCandidate := range []struct {
		name string
		sddl string
	}{
		{"dir", sddl},
	} {
		parsedSD, err := windows.SecurityDescriptorFromString(sddlCandidate.sddl)
		if err != nil {
			t.Fatalf("SecurityDescriptorFromString(%s) failed: %v", sddlCandidate.name, err)
		}
		dacl, _, err := parsedSD.DACL()
		if err != nil || dacl == nil {
			t.Fatalf("DACL(%s) failed: dacl=%v err=%v", sddlCandidate.name, dacl, err)
		}
		if roundTrip := parsedSD.String(); !strings.Contains(roundTrip, "D:P") || !strings.Contains(roundTrip, sampleSID) {
			t.Fatalf("round-trip SDDL(%s) = %q missing D:P or %s", sddlCandidate.name, roundTrip, sampleSID)
		}
	}

	fileSDDL, err := BuildProgramDataFileSDDL(sampleSID)
	if err != nil {
		t.Fatalf("BuildProgramDataFileSDDL failed: %v", err)
	}
	parsedFileSD, err := windows.SecurityDescriptorFromString(fileSDDL)
	if err != nil {
		t.Fatalf("SecurityDescriptorFromString(fileSDDL) failed: %v", err)
	}
	if dacl, _, err := parsedFileSD.DACL(); err != nil || dacl == nil {
		t.Fatalf("DACL(fileSDDL) failed: dacl=%v err=%v", dacl, err)
	}

	// Exercise EnsureProgramDataACLs in t.TempDir() using current user's SID.
	tok, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatalf("OpenCurrentProcessToken: %v", err)
	}
	defer tok.Close()
	tu, err := tok.GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser: %v", err)
	}
	curSID := tu.User.Sid.String()

	dataDir := filepath.Join(t.TempDir(), "AntigravityWatchdog")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	statePath := filepath.Join(dataDir, "state.json")
	if err := state.SaveAtomic(statePath, state.Default()); err != nil {
		t.Fatalf("SaveAtomic state.json: %v", err)
	}

	// Restore owner write/delete permissions in cleanup so t.TempDir() RemoveAll succeeds
	// when running on an unvirtualized host filesystem.
	t.Cleanup(func() {
		restoreSD, err := windows.SecurityDescriptorFromString("D:P(A;OICI;GA;;;" + curSID + ")(A;OICI;GA;;;SY)(A;OICI;GA;;;BA)")
		if err != nil {
			return
		}
		dacl, _, err := restoreSD.DACL()
		if err != nil {
			return
		}
		for _, p := range []string{
			statePath,
			filepath.Join(dataDir, "incidents"),
			filepath.Join(dataDir, "logs"),
			dataDir,
		} {
			_ = windows.SetNamedSecurityInfo(
				p,
				windows.SE_FILE_OBJECT,
				windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
				nil, nil, dacl, nil,
			)
		}
	})

	if err := EnsureProgramDataACLs(dataDir, curSID); err != nil {
		t.Fatalf("EnsureProgramDataACLs failed: %v", err)
	}

	for _, dir := range []string{dataDir, filepath.Join(dataDir, "incidents"), filepath.Join(dataDir, "logs")} {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("expected directory %q to exist: %v", dir, err)
		}
		sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatalf("GetNamedSecurityInfo(%q): %v", dir, err)
		}
		gotSDDL := sd.String()
		if strings.Contains(gotSDDL, "D:P") {
			if !strings.Contains(gotSDDL, curSID) {
				t.Fatalf("%q DACL %q should mention user SID %q", dir, gotSDDL, curSID)
			}
		} else {
			t.Logf("%q DACL remained inherited (%s); environment ignores SetNamedSecurityInfo writes", dir, gotSDDL)
		}
	}
}

func TestInstallAndUninstallDryPathInTempDir(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	profileDir := filepath.Join(tmp, "user")
	geminiConfigDir := filepath.Join(profileDir, ".gemini", "config")
	if err := os.MkdirAll(geminiConfigDir, 0o755); err != nil {
		t.Fatalf("mkdir gemini config: %v", err)
	}
	hooksPath := filepath.Join(geminiConfigDir, "hooks.json")
	if err := os.WriteFile(hooksPath, []byte("{\n  \"other-plugin\": {\"enabled\": true}\n}\n"), 0o644); err != nil {
		t.Fatalf("write initial hooks.json: %v", err)
	}

	dataDir := filepath.Join(tmp, "ProgramData", "AntigravityWatchdog")
	installDir := filepath.Join(tmp, "Program Files", "AntigravityWatchdog")
	watchdogExe := filepath.Join(installDir, "ag-watchdog.exe")
	hookExe := filepath.Join(installDir, "ag-hook.exe")
	const testSID = "S-1-5-21-100-200-300-1001"

	var (
		aclCalledWithDir  string
		aclCalledWithSID  string
		svcName           string
		svcExe            string
		svcCfg            mgr.Config
		svcArgs           []string
		svcStarted        bool
		trayTaskName      string
		trayExe           string
		trayUser          string
		unregisteredSvc   string
		unregisteredTray  string
	)

	deps := installDeps{
		applyACLs: func(dir, sid string) error {
			aclCalledWithDir = dir
			aclCalledWithSID = sid
			if err := os.MkdirAll(filepath.Join(dir, "incidents"), 0o755); err != nil {
				return err
			}
			return os.MkdirAll(filepath.Join(dir, "logs"), 0o755)
		},
		registerService: func(name, exePath string, cfg mgr.Config, startNow bool, args ...string) error {
			svcName = name
			svcExe = exePath
			svcCfg = cfg
			svcStarted = startNow
			svcArgs = append([]string(nil), args...)
			return nil
		},
		unregisterService: func(name string) error {
			unregisteredSvc = name
			return nil
		},
		registerTrayTask: func(taskName, exePath, user string) error {
			trayTaskName = taskName
			trayExe = exePath
			trayUser = user
			return nil
		},
		unregisterTrayTask: func(taskName string) error {
			unregisteredTray = taskName
			return nil
		},
	}

	opts := InstallOptions{
		InstallDir:        installDir,
		DataDir:           dataDir,
		WatchdogExePath:   watchdogExe,
		HookExePath:       hookExe,
		UserProfile:       profileDir,
		UserSID:           testSID,
		StartNow:          true,
		HooksPathOverride: hooksPath,
	}

	if err := installWithDeps(opts, deps); err != nil {
		t.Fatalf("installWithDeps failed: %v", err)
	}

	if aclCalledWithDir != dataDir || aclCalledWithSID != testSID {
		t.Fatalf("applyACLs called with (%q, %q), want (%q, %q)", aclCalledWithDir, aclCalledWithSID, dataDir, testSID)
	}
	if svcName != ServiceName || svcExe != watchdogExe || svcCfg.StartType != mgr.StartAutomatic || !svcStarted {
		t.Fatalf("unexpected service registration: name=%q exe=%q startType=%d started=%v", svcName, svcExe, svcCfg.StartType, svcStarted)
	}
	if len(svcArgs) != 1 || svcArgs[0] != "service" {
		t.Fatalf("service args = %v, want [service]", svcArgs)
	}
	if trayTaskName != TrayTaskName || trayExe != watchdogExe || trayUser != testSID {
		t.Fatalf("unexpected tray task registration: name=%q exe=%q user=%q", trayTaskName, trayExe, trayUser)
	}

	loadedCfg, err := config.Load(filepath.Join(dataDir, "config.json"))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if loadedCfg.UserProfile != profileDir || loadedCfg.UserSID != testSID || loadedCfg.GeminiRoot != filepath.Join(profileDir, ".gemini") {
		t.Fatalf("unexpected config.json: %+v", loadedCfg)
	}

	loadedState, err := state.Load(filepath.Join(dataDir, "state.json"))
	if err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if loadedState.GlobalState != state.StateNormal {
		t.Fatalf("state.GlobalState = %q, want NORMAL", loadedState.GlobalState)
	}

	// Re-installing must preserve an existing TRIPPED state.json rather than resetting it.
	tripped := state.Default()
	tripped.GlobalState = state.StateTripped
	tripped.TripID = "trip-1"
	if err := state.SaveAtomic(filepath.Join(dataDir, "state.json"), tripped); err != nil {
		t.Fatalf("SaveAtomic tripped: %v", err)
	}
	if err := installWithDeps(opts, deps); err != nil {
		t.Fatalf("second installWithDeps failed: %v", err)
	}
	reloadedState, err := state.Load(filepath.Join(dataDir, "state.json"))
	if err != nil {
		t.Fatalf("state.Load after reinstall: %v", err)
	}
	if reloadedState.GlobalState != state.StateTripped || reloadedState.TripID != "trip-1" {
		t.Fatalf("reinstall overwrote existing state: %+v", reloadedState)
	}

	// Verify hooks.json merged cleanly.
	hooksBytes, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json: %v", err)
	}
	var hooksMap map[string]any
	if err := json.Unmarshal(hooksBytes, &hooksMap); err != nil {
		t.Fatalf("unmarshal hooks.json: %v", err)
	}
	if _, ok := hooksMap["other-plugin"]; !ok {
		t.Fatalf("other-plugin missing after install")
	}
	if _, ok := hooksMap["antigravity-watchdog"]; !ok {
		t.Fatalf("antigravity-watchdog missing after install")
	}

	// Uninstall must clean up service, tray task, and antigravity-watchdog key only.
	uOpts := UninstallOptions{
		InstallDir:        installDir,
		DataDir:           dataDir,
		UserProfile:       profileDir,
		UserSID:           testSID,
		HooksPathOverride: hooksPath,
	}
	if err := uninstallWithDeps(uOpts, deps); err != nil {
		t.Fatalf("uninstallWithDeps failed: %v", err)
	}
	if unregisteredSvc != ServiceName {
		t.Fatalf("unregistered service = %q, want %q", unregisteredSvc, ServiceName)
	}
	if unregisteredTray != TrayTaskName {
		t.Fatalf("unregistered tray task = %q, want %q", unregisteredTray, TrayTaskName)
	}

	hooksAfterBytes, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json after uninstall: %v", err)
	}
	var hooksAfter map[string]any
	if err := json.Unmarshal(hooksAfterBytes, &hooksAfter); err != nil {
		t.Fatalf("unmarshal hooks.json after uninstall: %v", err)
	}
	if _, ok := hooksAfter["antigravity-watchdog"]; ok {
		t.Fatalf("antigravity-watchdog still present after uninstall")
	}
	if _, ok := hooksAfter["other-plugin"]; !ok {
		t.Fatalf("other-plugin lost after uninstall")
	}
}

func decodeUTF16LEWithBOM(t *testing.T, raw []byte) string {
	t.Helper()
	if len(raw) < 2 || raw[0] != 0xFF || raw[1] != 0xFE {
		t.Fatalf("expected UTF-16LE BOM (0xFF 0xFE), got %v", raw[:min(4, len(raw))])
	}
	body := raw[2:]
	if len(body)%2 != 0 {
		t.Fatalf("odd UTF-16LE byte length: %d", len(body))
	}
	units := make([]uint16, len(body)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(body[i*2:])
	}
	return string(utf16.Decode(units))
}

func TestRegisterTrayScheduledTaskXML(t *testing.T) {
	t.Parallel()

	const sampleSID = "S-1-5-21-100-200-300-1001"
	exePath := `C:\Program Files\A&B\ag-watchdog.exe`

	if _, err := BuildTrayTaskXML("", sampleSID); err == nil {
		t.Fatalf("expected error for empty exePath")
	}
	if _, err := BuildTrayTaskXML(exePath, "invalid-sid"); err == nil {
		t.Fatalf("expected error for invalid SID")
	}

	var (
		gotCmd  string
		gotArgs []string
		xmlPath string
		xmlText string
	)
	err := registerTrayScheduledTaskWithRunner(TrayTaskName, exePath, sampleSID, func(name string, args ...string) ([]byte, error) {
		gotCmd = name
		gotArgs = append([]string(nil), args...)
		if len(args) >= 6 && args[4] == "/XML" {
			xmlPath = args[5]
			raw, readErr := os.ReadFile(xmlPath)
			if readErr != nil {
				return nil, readErr
			}
			xmlText = decodeUTF16LEWithBOM(t, raw)
		}
		return []byte("SUCCESS"), nil
	})
	if err != nil {
		t.Fatalf("registerTrayScheduledTaskWithRunner failed: %v", err)
	}

	if gotCmd != "schtasks.exe" {
		t.Fatalf("command = %q, want schtasks.exe", gotCmd)
	}
	if len(gotArgs) != 6 || gotArgs[0] != "/Create" || gotArgs[1] != "/F" || gotArgs[2] != "/TN" || gotArgs[3] != TrayTaskName || gotArgs[4] != "/XML" {
		t.Fatalf("unexpected schtasks args: %v", gotArgs)
	}
	if _, statErr := os.Stat(xmlPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("temporary XML file %q was not cleaned up (stat err=%v)", xmlPath, statErr)
	}

	for _, want := range []string{
		`<?xml version="1.0" encoding="UTF-16"?>`,
		"<LogonTrigger>",
		"<UserId>" + sampleSID + "</UserId>",
		`<Principal id="Author">`,
		"<LogonType>InteractiveToken</LogonType>",
		"<Command>C:\\Program Files\\A&amp;B\\ag-watchdog.exe</Command>",
		"<Arguments>tray</Arguments>",
	} {
		if !strings.Contains(xmlText, want) {
			t.Fatalf("task XML missing %q:\n%s", want, xmlText)
		}
	}
}

func TestUnregisterTrayScheduledTaskErrors(t *testing.T) {
	t.Parallel()

	// Success.
	err := unregisterTrayScheduledTaskWithRunner(TrayTaskName, func(name string, args ...string) ([]byte, error) {
		if name != "schtasks.exe" || len(args) != 4 || args[0] != "/Delete" || args[1] != "/F" || args[2] != "/TN" || args[3] != TrayTaskName {
			t.Fatalf("unexpected delete args: %s %v", name, args)
		}
		return []byte("SUCCESS"), nil
	})
	if err != nil {
		t.Fatalf("expected nil on successful delete, got: %v", err)
	}

	// Task absent should be ignored.
	for _, msg := range []string{
		"ERROR: The system cannot find the file specified.",
		`ERROR: The specified task name "AntigravityWatchdogTray" does not exist in the system.`,
	} {
		err := unregisterTrayScheduledTaskWithRunner(TrayTaskName, func(string, ...string) ([]byte, error) {
			return []byte(msg), errors.New("exit status 1")
		})
		if err != nil {
			t.Fatalf("expected nil for not-found message %q, got: %v", msg, err)
		}
	}

	// Real errors (Access Denied / RPC unavailable) must be surfaced.
	for _, msg := range []string{
		"ERROR: Access is denied.",
		"ERROR: The RPC server is unavailable.",
	} {
		err := unregisterTrayScheduledTaskWithRunner(TrayTaskName, func(string, ...string) ([]byte, error) {
			return []byte(msg), errors.New("exit status 1")
		})
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Fatalf("expected real error containing %q, got: %v", msg, err)
		}
	}
}

func TestHooksJSONWithUTF8BOM(t *testing.T) {
	t.Parallel()

	hookExe := `C:\Program Files\AntigravityWatchdog\ag-hook.exe`
	bom := []byte{0xEF, 0xBB, 0xBF}
	existing := append(bom, []byte(`{"other-plugin":{"enabled":true}}`)...)

	merged, err := MergeHooksJSON(existing, hookExe)
	if err != nil {
		t.Fatalf("MergeHooksJSON with BOM failed: %v", err)
	}
	var mergedMap map[string]any
	if err := json.Unmarshal(merged, &mergedMap); err != nil {
		t.Fatalf("unmarshal merged: %v", err)
	}
	if _, ok := mergedMap["antigravity-watchdog"]; !ok {
		t.Fatal("antigravity-watchdog missing after BOM merge")
	}
	if _, ok := mergedMap["other-plugin"]; !ok {
		t.Fatal("other-plugin missing after BOM merge")
	}

	removed, err := RemoveHooksJSON(append([]byte{0xEF, 0xBB, 0xBF}, merged...))
	if err != nil {
		t.Fatalf("RemoveHooksJSON with BOM failed: %v", err)
	}
	var removedMap map[string]any
	if err := json.Unmarshal(removed, &removedMap); err != nil {
		t.Fatalf("unmarshal removed: %v", err)
	}
	if _, ok := removedMap["antigravity-watchdog"]; ok {
		t.Fatal("antigravity-watchdog still present after BOM remove")
	}
	if _, ok := removedMap["other-plugin"]; !ok {
		t.Fatal("other-plugin missing after BOM remove")
	}

	// File containing only UTF-8 BOM + whitespace must treat as empty cleanly.
	bomOnlyPath := filepath.Join(t.TempDir(), "hooks.json")
	if err := os.WriteFile(bomOnlyPath, []byte{0xEF, 0xBB, 0xBF, ' ', '\n'}, 0o644); err != nil {
		t.Fatalf("WriteFile bom-only: %v", err)
	}
	if err := RemoveHooksFile(bomOnlyPath); err != nil {
		t.Fatalf("RemoveHooksFile bom-only failed: %v", err)
	}
	if err := MergeHooksFile(bomOnlyPath, hookExe); err != nil {
		t.Fatalf("MergeHooksFile bom-only failed: %v", err)
	}
}

func TestUninstallCleansHooksViaConfigFallback(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	profileDir := filepath.Join(tmp, "userA")
	geminiConfigDir := filepath.Join(profileDir, ".gemini", "config")
	if err := os.MkdirAll(geminiConfigDir, 0o755); err != nil {
		t.Fatalf("mkdir gemini config: %v", err)
	}
	hooksPath := filepath.Join(geminiConfigDir, "hooks.json")
	if err := os.WriteFile(hooksPath, []byte(`{"other-plugin":{"enabled":true}}`), 0o644); err != nil {
		t.Fatalf("write initial hooks.json: %v", err)
	}

	dataDir := filepath.Join(tmp, "ProgramData", "AntigravityWatchdog")
	installDir := filepath.Join(tmp, "Program Files", "AntigravityWatchdog")
	const testSID = "S-1-5-21-100-200-300-1001"

	deps := installDeps{
		resolveTargetUser: ResolveTargetUser,
		applyACLs: func(dir, sid string) error {
			return os.MkdirAll(dir, 0o755)
		},
		registerService: func(string, string, mgr.Config, bool, ...string) error { return nil },
		unregisterService: func(string) error { return nil },
		registerTrayTask: func(string, string, string) error { return nil },
		unregisterTrayTask: func(string) error { return nil },
	}

	if err := installWithDeps(InstallOptions{
		InstallDir:  installDir,
		DataDir:     dataDir,
		UserProfile: profileDir,
		UserSID:     testSID,
	}, deps); err != nil {
		t.Fatalf("installWithDeps failed: %v", err)
	}

	// Simulate uninstall run from a different admin account lacking .gemini where ResolveTargetUser fails.
	deps.resolveTargetUser = func(string, string) (string, string, error) {
		return "", "", errors.New("admin account has no .gemini")
	}
	if err := uninstallWithDeps(UninstallOptions{
		InstallDir: installDir,
		DataDir:    dataDir,
		RemoveData: true,
	}, deps); err != nil {
		t.Fatalf("uninstallWithDeps fallback failed: %v", err)
	}

	rawHooks, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json after fallback uninstall: %v", err)
	}
	var hooksMap map[string]any
	if err := json.Unmarshal(rawHooks, &hooksMap); err != nil {
		t.Fatalf("unmarshal hooks.json: %v", err)
	}
	if _, ok := hooksMap["antigravity-watchdog"]; ok {
		t.Fatal("antigravity-watchdog was NOT removed via config.json fallback")
	}
	if _, ok := hooksMap["other-plugin"]; !ok {
		t.Fatal("other-plugin lost during fallback uninstall")
	}
	if _, statErr := os.Stat(dataDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected DataDir removed with RemoveData=true, stat err=%v", statErr)
	}
}

func TestInstallStagesBinariesToInstallDir(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	profileDir := filepath.Join(tmp, "userA")
	geminiDir := filepath.Join(profileDir, ".gemini", "config")
	if err := os.MkdirAll(geminiDir, 0o755); err != nil {
		t.Fatalf("mkdir gemini: %v", err)
	}
	srcDir := filepath.Join(tmp, "下载包")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir srcDir: %v", err)
	}
	srcWatchdog := filepath.Join(srcDir, "ag-watchdog.exe")
	srcHook := filepath.Join(srcDir, "ag-hook.exe")
	if err := os.WriteFile(srcWatchdog, []byte("FAKE_WATCHDOG_EXE_V1"), 0o755); err != nil {
		t.Fatalf("write srcWatchdog: %v", err)
	}
	if err := os.WriteFile(srcHook, []byte("FAKE_HOOK_EXE_V1"), 0o755); err != nil {
		t.Fatalf("write srcHook: %v", err)
	}

	installDir := filepath.Join(tmp, "Program Files", "AntigravityWatchdog")
	dataDir := filepath.Join(tmp, "ProgramData", "AntigravityWatchdog")
	hooksPath := filepath.Join(geminiDir, "hooks.json")

	stopCount := 0
	var registeredBinaryPath string
	deps := installDeps{
		resolveTargetUser: ResolveTargetUser,
		applyACLs: func(dir, sid string) error {
			return os.MkdirAll(dir, 0o755)
		},
		stopService: func(name string) error {
			stopCount++
			return nil
		},
		registerService: func(name, exePath string, cfg mgr.Config, startNow bool, args ...string) error {
			registeredBinaryPath = exePath
			return nil
		},
		unregisterService:  func(string) error { return nil },
		registerTrayTask:   func(string, string, string) error { return nil },
		unregisterTrayTask: func(string) error { return nil },
	}

	const testSID = "S-1-5-21-100-200-300-1001"
	if err := installWithDeps(InstallOptions{
		InstallDir:        installDir,
		DataDir:           dataDir,
		StageBinaries:     true,
		SourceWatchdogExe: srcWatchdog,
		SourceHookExe:     srcHook,
		UserProfile:       profileDir,
		UserSID:           testSID,
		HooksPathOverride: hooksPath,
	}, deps); err != nil {
		t.Fatalf("installWithDeps stage failed: %v", err)
	}

	if stopCount != 1 {
		t.Fatalf("stopService count = %d, want 1", stopCount)
	}
	dstWatchdog := filepath.Join(installDir, "ag-watchdog.exe")
	dstHook := filepath.Join(installDir, "ag-hook.exe")
	if registeredBinaryPath != dstWatchdog {
		t.Fatalf("registeredBinaryPath = %q, want %q", registeredBinaryPath, dstWatchdog)
	}
	gotW, err := os.ReadFile(dstWatchdog)
	if err != nil || string(gotW) != "FAKE_WATCHDOG_EXE_V1" {
		t.Fatalf("staged watchdog mismatch: err=%v data=%q", err, string(gotW))
	}
	gotH, err := os.ReadFile(dstHook)
	if err != nil || string(gotH) != "FAKE_HOOK_EXE_V1" {
		t.Fatalf("staged hook mismatch: err=%v data=%q", err, string(gotH))
	}
	rawHooks, err := os.ReadFile(hooksPath)
	if err != nil || !strings.Contains(string(rawHooks), filepath.Base(dstHook)) {
		t.Fatalf("hooks.json missing staged hook path: err=%v raw=%s", err, string(rawHooks))
	}

	// Re-installing from already-staged InstallDir must skip stopService and self-copy cleanly.
	stopCount = 0
	if err := installWithDeps(InstallOptions{
		InstallDir:        installDir,
		DataDir:           dataDir,
		StageBinaries:     true,
		SourceWatchdogExe: dstWatchdog,
		SourceHookExe:     dstHook,
		UserProfile:       profileDir,
		UserSID:           testSID,
		HooksPathOverride: hooksPath,
	}, deps); err != nil {
		t.Fatalf("self-reinstall from InstallDir failed: %v", err)
	}
	if stopCount != 0 {
		t.Fatalf("self-reinstall stopService count = %d, want 0", stopCount)
	}
}

func TestInstallMigratesLegacyRepeatToolDefaultsOnly(t *testing.T) {
	t.Parallel()

	newFakeDeps := func() installDeps {
		return installDeps{
			resolveTargetUser: ResolveTargetUser,
			applyACLs: func(dir, sid string) error {
				return os.MkdirAll(dir, 0o755)
			},
			stopService:        func(string) error { return nil },
			registerService:    func(string, string, mgr.Config, bool, ...string) error { return nil },
			unregisterService:  func(string) error { return nil },
			registerTrayTask:   func(string, string, string) error { return nil },
			unregisterTrayTask: func(string) error { return nil },
		}
	}

	const testSID = "S-1-5-21-100-200-300-1001"

	t.Run("migrates_untouched_legacy_defaults", func(t *testing.T) {
		tmp := t.TempDir()
		profileDir := filepath.Join(tmp, "user")
		dataDir := filepath.Join(tmp, "data")
		if err := os.MkdirAll(filepath.Join(profileDir, ".gemini", "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatal(err)
		}
		legacyCfg := config.Default(profileDir, testSID)
		legacyCfg.BehaviorGuard.RepeatToolWarnCount = 3
		legacyCfg.BehaviorGuard.RepeatToolWarnWindowSec = 60
		legacyCfg.BehaviorGuard.RepeatToolAskCount = 5
		legacyCfg.BehaviorGuard.RepeatToolAskWindowSec = 120
		if err := config.SaveAtomic(filepath.Join(dataDir, "config.json"), legacyCfg); err != nil {
			t.Fatal(err)
		}

		if err := installWithDeps(InstallOptions{
			InstallDir:        filepath.Join(tmp, "bin"),
			DataDir:           dataDir,
			UserProfile:       profileDir,
			UserSID:           testSID,
			HooksPathOverride: filepath.Join(profileDir, ".gemini", "config", "hooks.json"),
		}, newFakeDeps()); err != nil {
			t.Fatalf("installWithDeps: %v", err)
		}

		got, err := config.Load(filepath.Join(dataDir, "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		if got.BehaviorGuard.RepeatToolWarnCount != 0 || got.BehaviorGuard.RepeatToolAskCount != 10 || got.BehaviorGuard.RepeatToolAskWindowSec != 300 {
			t.Fatalf("legacy defaults not migrated: %+v", got.BehaviorGuard)
		}
	})

	t.Run("preserves_custom_thresholds", func(t *testing.T) {
		tmp := t.TempDir()
		profileDir := filepath.Join(tmp, "user")
		dataDir := filepath.Join(tmp, "data")
		if err := os.MkdirAll(filepath.Join(profileDir, ".gemini", "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatal(err)
		}
		customCfg := config.Default(profileDir, testSID)
		customCfg.BehaviorGuard.RepeatToolWarnCount = 4
		customCfg.BehaviorGuard.RepeatToolAskCount = 7
		customCfg.BehaviorGuard.RepeatToolAskWindowSec = 180
		if err := config.SaveAtomic(filepath.Join(dataDir, "config.json"), customCfg); err != nil {
			t.Fatal(err)
		}

		if err := installWithDeps(InstallOptions{
			InstallDir:        filepath.Join(tmp, "bin"),
			DataDir:           dataDir,
			UserProfile:       profileDir,
			UserSID:           testSID,
			HooksPathOverride: filepath.Join(profileDir, ".gemini", "config", "hooks.json"),
		}, newFakeDeps()); err != nil {
			t.Fatalf("installWithDeps: %v", err)
		}

		got, err := config.Load(filepath.Join(dataDir, "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		if got.BehaviorGuard.RepeatToolWarnCount != 4 || got.BehaviorGuard.RepeatToolAskCount != 7 || got.BehaviorGuard.RepeatToolAskWindowSec != 180 {
			t.Fatalf("custom thresholds were overwritten: %+v", got.BehaviorGuard)
		}
	})
}


