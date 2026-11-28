package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// ResolveTargetUser determines the target interactive user's profile path and SID.
// It validates that <profile>\.gemini exists and never silently falls back to a
// profile lacking .gemini.
func ResolveTargetUser(overrideProfile, overrideSID string) (profile, sid string, err error) {
	return resolveTargetUserWithDetector(detectInteractiveOrCurrentUser, overrideProfile, overrideSID)
}

func resolveTargetUserWithDetector(
	detect func() (string, string, error),
	overrideProfile, overrideSID string,
) (profile, sid string, err error) {
	profile = strings.TrimSpace(overrideProfile)
	sid = strings.TrimSpace(overrideSID)

	if sid != "" {
		parsedSID, err := windows.StringToSid(sid)
		if err != nil {
			return "", "", fmt.Errorf("invalid --user-sid %q: %w", sid, err)
		}
		sid = parsedSID.String()
	}

	var detectedProfile, detectedSID string
	var detectErr error
	if profile == "" || sid == "" {
		detectedProfile, detectedSID, detectErr = detect()
	}

	if profile == "" {
		if detectErr != nil || strings.TrimSpace(detectedProfile) == "" {
			return "", "", fmt.Errorf(
				"could not determine target user profile (%v); please pass --user-profile and --user-sid explicitly",
				detectErr,
			)
		}
		profile = filepath.Clean(detectedProfile)
	} else {
		profile = filepath.Clean(profile)
	}

	if err := validateGeminiProfile(profile); err != nil {
		return "", "", err
	}

	if sid != "" {
		return profile, sid, nil
	}

	if detectErr == nil && detectedProfile != "" && strings.EqualFold(filepath.Clean(detectedProfile), profile) && detectedSID != "" {
		parsedSID, err := windows.StringToSid(detectedSID)
		if err != nil {
			return "", "", fmt.Errorf("invalid detected SID %q: %w", detectedSID, err)
		}
		return profile, parsedSID.String(), nil
	}

	accountName := filepath.Base(profile)
	if accountName != "" && accountName != "." && accountName != string(filepath.Separator) {
		if lookedUpSID, _, _, err := windows.LookupSID("", accountName); err == nil && lookedUpSID != nil {
			return profile, lookedUpSID.String(), nil
		}
	}

	return "", "", fmt.Errorf(
		"could not resolve user SID for profile %q; please pass --user-sid explicitly",
		profile,
	)
}

func validateGeminiProfile(profile string) error {
	geminiDir := filepath.Join(profile, ".gemini")
	info, err := os.Stat(geminiDir)
	if err != nil || !info.IsDir() {
		return fmt.Errorf(
			"gemini directory not found at %q; please pass --user-profile and --user-sid explicitly",
			geminiDir,
		)
	}
	return nil
}

func detectInteractiveOrCurrentUser() (string, string, error) {
	sessionID := windows.WTSGetActiveConsoleSessionId()
	if sessionID != 0xFFFFFFFF {
		var wtsToken windows.Token
		if err := windows.WTSQueryUserToken(sessionID, &wtsToken); err == nil {
			defer wtsToken.Close()
			if profile, sid, err := tokenProfileAndSID(wtsToken); err == nil {
				return profile, sid, nil
			}
		}
	}

	tok, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return "", "", fmt.Errorf("open current process token: %w", err)
	}
	defer tok.Close()
	return tokenProfileAndSID(tok)
}

func tokenProfileAndSID(tok windows.Token) (string, string, error) {
	profile, err := tok.GetUserProfileDirectory()
	if err != nil {
		return "", "", fmt.Errorf("get user profile directory: %w", err)
	}
	tu, err := tok.GetTokenUser()
	if err != nil {
		return "", "", fmt.Errorf("get token user: %w", err)
	}
	if tu == nil || tu.User.Sid == nil {
		return "", "", errors.New("token user SID is nil")
	}
	return profile, tu.User.Sid.String(), nil
}

// BuildProgramDataSDDL builds a protected DACL SDDL string granting SYSTEM and
// Builtin Administrators full control and the target user read/traverse access.
func BuildProgramDataSDDL(userSID string) (string, error) {
	parsedSID, err := windows.StringToSid(strings.TrimSpace(userSID))
	if err != nil {
		return "", fmt.Errorf("invalid user SID %q: %w", userSID, err)
	}
	return fmt.Sprintf("D:P(A;OICI;GA;;;SY)(A;OICI;GA;;;BA)(A;OICI;GRGX;;;%s)", parsedSID.String()), nil
}

// BuildProgramDataFileSDDL builds a protected DACL SDDL string for individual files
// such as state.json, granting SYSTEM and Builtin Administrators full control
// and the target user read/execute access only.
func BuildProgramDataFileSDDL(userSID string) (string, error) {
	parsedSID, err := windows.StringToSid(strings.TrimSpace(userSID))
	if err != nil {
		return "", fmt.Errorf("invalid user SID %q: %w", userSID, err)
	}
	return fmt.Sprintf("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;FRFX;;;%s)", parsedSID.String()), nil
}

// EnsureProgramDataACLs creates dataDir, incidents, and logs directories and
// enforces protected DACLs restricting writes to SYSTEM and Builtin Administrators.
func EnsureProgramDataACLs(dataDir, userSID string) error {
	if strings.TrimSpace(dataDir) == "" {
		return errors.New("data directory must not be empty")
	}
	dirSDDL, err := BuildProgramDataSDDL(userSID)
	if err != nil {
		return err
	}
	fileSDDL, err := BuildProgramDataFileSDDL(userSID)
	if err != nil {
		return err
	}

	incidentsDir := filepath.Join(dataDir, "incidents")
	logsDir := filepath.Join(dataDir, "logs")
	for _, dir := range []string{dataDir, incidentsDir, logsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create directory %q: %w", dir, err)
		}
	}

	for _, dir := range []string{dataDir, incidentsDir, logsDir} {
		if err := applyProtectedSDDL(dir, dirSDDL); err != nil {
			return err
		}
	}

	statePath := filepath.Join(dataDir, "state.json")
	if _, err := os.Stat(statePath); err == nil {
		if err := applyProtectedSDDL(statePath, fileSDDL); err != nil {
			return err
		}
	}

	return nil
}

func applyProtectedSDDL(path, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("parse SDDL %q: %w", sddl, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("extract DACL from SDDL %q: %w", sddl, err)
	}
	err = windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	)
	if err != nil {
		return fmt.Errorf("set protected DACL on %q: %w", path, err)
	}
	return nil
}
