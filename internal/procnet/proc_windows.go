//go:build windows

package procnet

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	defaultServerExeName = "language_server.exe"
	expectedParentExe    = "Antigravity.exe"
)

// ServerProcess describes a validated Antigravity language_server.exe process.
type ServerProcess struct {
	PID       uint32
	ExePath   string
	ParentPID uint32
}

// ValidateServerCandidate verifies that exePath resides inside an Antigravity directory,
// uses a language_server*.exe binary name, and was spawned by Antigravity.exe.
func ValidateServerCandidate(exePath, parentName string) bool {
	trimmedExe := strings.TrimSpace(exePath)
	trimmedParent := strings.TrimSpace(parentName)
	if trimmedExe == "" || trimmedParent == "" {
		return false
	}

	parentBase := filepath.Base(trimmedParent)
	if !strings.EqualFold(parentBase, expectedParentExe) {
		return false
	}

	cleanExe := filepath.Clean(trimmedExe)
	if !filepath.IsAbs(cleanExe) {
		return false
	}

	exeBase := strings.ToLower(filepath.Base(cleanExe))
	if !strings.HasPrefix(exeBase, "language_server") || !strings.HasSuffix(exeBase, ".exe") {
		return false
	}

	dir := strings.ToLower(filepath.Dir(cleanExe))
	for _, seg := range strings.FieldsFunc(dir, func(r rune) bool {
		return r == '\\' || r == '/'
	}) {
		if strings.Contains(seg, "antigravity") {
			return true
		}
	}
	return false
}

// FindLanguageServer enumerates running processes matching exeName and returns those
// validated as genuine Antigravity language server instances.
func FindLanguageServer(exeName string) ([]ServerProcess, error) {
	targetExe := strings.TrimSpace(exeName)
	if targetExe == "" {
		targetExe = defaultServerExeName
	}

	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("CreateToolhelp32Snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)

	var entries []windows.ProcessEntry32
	byPID := make(map[uint32]windows.ProcessEntry32)

	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))

	if err := windows.Process32First(snap, &pe); err != nil {
		if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
			return nil, nil
		}
		return nil, fmt.Errorf("Process32First: %w", err)
	}

	for {
		entries = append(entries, pe)
		byPID[pe.ProcessID] = pe

		pe = windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(pe))}
		if err := windows.Process32Next(snap, &pe); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				break
			}
			return nil, fmt.Errorf("Process32Next: %w", err)
		}
	}

	var result []ServerProcess
	for _, entry := range entries {
		procName := windows.UTF16ToString(entry.ExeFile[:])
		if !strings.EqualFold(procName, targetExe) {
			continue
		}

		exePath, err := queryProcessImagePath(entry.ProcessID)
		if err != nil {
			continue
		}

		parentName := resolveParentImageName(entry.ParentProcessID, byPID)
		if !ValidateServerCandidate(exePath, parentName) {
			continue
		}

		result = append(result, ServerProcess{
			PID:       entry.ProcessID,
			ExePath:   exePath,
			ParentPID: entry.ParentProcessID,
		})
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].PID < result[j].PID
	})
	return result, nil
}

func resolveParentImageName(parentPID uint32, byPID map[uint32]windows.ProcessEntry32) string {
	if parentPID == 0 {
		return ""
	}
	if parentPath, err := queryProcessImagePath(parentPID); err == nil && parentPath != "" {
		return filepath.Base(parentPath)
	}
	if parentEntry, ok := byPID[parentPID]; ok {
		return windows.UTF16ToString(parentEntry.ExeFile[:])
	}
	return ""
}

func queryProcessImagePath(pid uint32) (string, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)

	for _, bufSize := range []uint32{1024, windows.MAX_LONG_PATH} {
		buf := make([]uint16, bufSize)
		size := bufSize
		err := windows.QueryFullProcessImageName(handle, 0, &buf[0], &size)
		if err == nil {
			return windows.UTF16ToString(buf[:size]), nil
		}
		if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
			return "", err
		}
	}
	return "", fmt.Errorf("QueryFullProcessImageName exceeded max path for PID %d", pid)
}
