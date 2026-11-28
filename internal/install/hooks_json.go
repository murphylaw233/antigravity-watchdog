package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	HooksNamespaceKey     = "antigravity-watchdog"
	HookCommandTimeoutSec = 3
)

type hookCommandEntry struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

type preToolUseEntry struct {
	Matcher string             `json:"matcher"`
	Hooks   []hookCommandEntry `json:"hooks"`
}

type watchdogHooksConfig struct {
	Enabled        bool               `json:"enabled"`
	SessionStart   []hookCommandEntry `json:"SessionStart"`
	PreInvocation  []hookCommandEntry `json:"PreInvocation"`
	PostInvocation []hookCommandEntry `json:"PostInvocation"`
	PreToolUse     []preToolUseEntry  `json:"PreToolUse"`
	Stop           []hookCommandEntry `json:"Stop"`
}

// MergeHooksJSON parses existing hooks.json bytes (treating empty/whitespace as {}),
// preserves all unrelated top-level keys, and writes only the "antigravity-watchdog"
// entry matching Spec 5.1 (never registering PostToolUse).
func MergeHooksJSON(existing []byte, hookExePath string) ([]byte, error) {
	cmd, err := quoteHookCommand(hookExePath)
	if err != nil {
		return nil, err
	}

	root, err := parseHooksObject(existing)
	if err != nil {
		return nil, err
	}

	entry := []hookCommandEntry{{
		Type:    "command",
		Command: cmd,
		Timeout: HookCommandTimeoutSec,
	}}
	block := watchdogHooksConfig{
		Enabled:        true,
		SessionStart:   entry,
		PreInvocation:  entry,
		PostInvocation: entry,
		PreToolUse: []preToolUseEntry{{
			Matcher: "*",
			Hooks:   entry,
		}},
		Stop: entry,
	}

	blockBytes, err := json.Marshal(block)
	if err != nil {
		return nil, fmt.Errorf("marshal %s hooks block: %w", HooksNamespaceKey, err)
	}
	root[HooksNamespaceKey] = json.RawMessage(blockBytes)

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal hooks.json: %w", err)
	}
	return append(out, '\n'), nil
}

// RemoveHooksJSON parses existing hooks.json bytes, deletes only the
// "antigravity-watchdog" key, and preserves all other top-level keys.
func RemoveHooksJSON(existing []byte) ([]byte, error) {
	root, err := parseHooksObject(existing)
	if err != nil {
		return nil, err
	}
	delete(root, HooksNamespaceKey)

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal hooks.json: %w", err)
	}
	return append(out, '\n'), nil
}

// MergeHooksFile atomically merges the watchdog hook entry into path.
func MergeHooksFile(path, hookExePath string) error {
	existing, err := readFileSharedIfExists(path)
	if err != nil {
		return fmt.Errorf("read hooks.json %q: %w", path, err)
	}
	merged, err := MergeHooksJSON(existing, hookExePath)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, merged)
}

// RemoveHooksFile atomically removes the watchdog hook entry from path if it exists.
func RemoveHooksFile(path string) error {
	existing, err := readFileSharedIfExists(path)
	if err != nil {
		return fmt.Errorf("read hooks.json %q: %w", path, err)
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(existing, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return nil
	}
	updated, err := RemoveHooksJSON(existing)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, updated)
}

func quoteHookCommand(hookExePath string) (string, error) {
	clean := strings.Trim(strings.TrimSpace(hookExePath), `"`)
	if clean == "" {
		return "", errors.New("hook executable path must not be empty")
	}
	return `"` + clean + `"`, nil
}

func parseHooksObject(existing []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(existing, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return make(map[string]json.RawMessage), nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return nil, fmt.Errorf("parse hooks.json: %w", err)
	}
	if root == nil {
		return nil, errors.New("hooks.json root must be a JSON object")
	}
	return root, nil
}

func readFileSharedIfExists(path string) ([]byte, error) {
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
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return nil, nil
		}
		return nil, err
	}
	f := os.NewFile(uintptr(handle), path)
	defer f.Close()
	return readAllFile(f)
}

func readAllFile(f *os.File) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(f); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %q: %w", dir, err)
	}

	tmpFile, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := windows.FlushFileBuffers(windows.Handle(tmpFile.Fd())); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("flush temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	fromPtr, err := windows.UTF16PtrFromString(tmpPath)
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}

	const flags = windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH
	var moveErr error
	for attempt := 0; attempt < 10; attempt++ {
		moveErr = windows.MoveFileEx(fromPtr, toPtr, flags)
		if moveErr == nil {
			cleanup = false
			return nil
		}
		if errors.Is(moveErr, windows.ERROR_SHARING_VIOLATION) || errors.Is(moveErr, windows.ERROR_ACCESS_DENIED) {
			if err := renamePosixFallback(tmpPath, path); err == nil {
				cleanup = false
				return nil
			}
			time.Sleep(time.Millisecond)
			continue
		}
		break
	}
	return fmt.Errorf("atomic replace %q: %w", path, moveErr)
}

func renamePosixFallback(srcPath, dstPath string) error {
	absDst, err := filepath.Abs(dstPath)
	if err != nil {
		return err
	}
	srcPtr, err := windows.UTF16PtrFromString(srcPath)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(
		srcPtr,
		windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)

	dstUTF16, err := windows.UTF16FromString(absDst)
	if err != nil {
		return err
	}
	nameWords := dstUTF16[:len(dstUTF16)-1]
	if len(nameWords) == 0 {
		return errors.New("empty destination path")
	}
	nameBytesLen := uint32(len(nameWords) * 2)

	const headerSize = 20
	buf := make([]byte, headerSize+int(nameBytesLen))
	const (
		fileRenameReplaceIfExists = 0x00000001
		fileRenamePosixSemantics  = 0x00000002
	)
	*(*uint32)(unsafe.Pointer(&buf[0])) = fileRenameReplaceIfExists | fileRenamePosixSemantics
	*(*uint32)(unsafe.Pointer(&buf[16])) = nameBytesLen
	dstBytes := unsafe.Slice((*byte)(unsafe.Pointer(&nameWords[0])), int(nameBytesLen))
	copy(buf[headerSize:], dstBytes)

	return windows.SetFileInformationByHandle(h, windows.FileRenameInfoEx, &buf[0], uint32(len(buf)))
}
