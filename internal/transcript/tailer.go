package transcript

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

const (
	defaultScanInterval = 5 * time.Second
	defaultActiveWindow = 10 * time.Minute
)

type fileState struct {
	convID string
	path   string
	offset int64
}

// Tailer incrementally tails Antigravity transcript.jsonl files strictly read-only
// using Windows shared-read flags so active writers are never blocked.
type Tailer struct {
	mu           sync.Mutex
	brainRoot    string
	files        map[string]*fileState
	order        []string
	lastScan     time.Time
	scanInterval time.Duration
	activeWindow time.Duration
	nowFn        func() time.Time
}

// NewTailer creates a Tailer rooted at <gemini_root>\antigravity\brain.
func NewTailer(brainRoot string) *Tailer {
	return &Tailer{
		brainRoot:    brainRoot,
		files:        make(map[string]*fileState),
		scanInterval: defaultScanInterval,
		activeWindow: defaultActiveWindow,
		nowFn:        time.Now,
	}
}

// RegisterFile adds a transcript path for incremental polling without resetting
// an already-tracked file's byte offset.
func (t *Tailer) RegisterFile(convID, path string) {
	if path == "" {
		return
	}
	clean := filepath.Clean(path)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.registerLocked(convID, clean)
}

func (t *Tailer) registerLocked(convID, cleanPath string) {
	if existing, ok := t.files[cleanPath]; ok {
		if existing.convID == "" && convID != "" {
			existing.convID = convID
		}
		return
	}
	t.files[cleanPath] = &fileState{
		convID: convID,
		path:   cleanPath,
	}
	t.order = append(t.order, cleanPath)
}

// ScanActiveFiles discovers <brainRoot>\<convID>\.system_generated\logs\transcript.jsonl
// files modified within the last 10 minutes relative to now and registers them.
func (t *Tailer) ScanActiveFiles(now time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.scanActiveFilesLocked(now)
}

func (t *Tailer) scanActiveFilesLocked(now time.Time) error {
	t.lastScan = now
	if t.brainRoot == "" {
		return nil
	}

	entries, err := os.ReadDir(t.brainRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read brain root %q: %w", t.brainRoot, err)
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		convID := entry.Name()
		candidate := filepath.Join(t.brainRoot, convID, ".system_generated", "logs", "transcript.jsonl")
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if now.Sub(info.ModTime()) <= t.activeWindow {
			t.registerLocked(convID, filepath.Clean(candidate))
		}
	}
	return nil
}

// Poll scans for newly active transcript files (throttled to once every 5s) and
// reads any newly appended complete lines across all registered files.
func (t *Tailer) Poll() ([]ParsedEvent, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.nowFn()
	if t.brainRoot != "" && (t.lastScan.IsZero() || now.Sub(t.lastScan) >= t.scanInterval) {
		if err := t.scanActiveFilesLocked(now); err != nil {
			return nil, err
		}
	}

	var allEvents []ParsedEvent
	for _, path := range t.order {
		fs := t.files[path]
		events, err := pollFile(fs)
		if err != nil {
			return allEvents, err
		}
		allEvents = append(allEvents, events...)
	}
	return allEvents, nil
}

func pollFile(fs *fileState) ([]ParsedEvent, error) {
	f, err := openFileSharedRead(fs.path)
	if err != nil {
		if isNotExistErr(err) {
			fs.offset = 0
			return nil, nil
		}
		return nil, fmt.Errorf("open transcript %q: %w", fs.path, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat transcript %q: %w", fs.path, err)
	}

	size := info.Size()
	if size < fs.offset {
		fs.offset = 0
	}
	if size == fs.offset {
		return nil, nil
	}

	if _, err := f.Seek(fs.offset, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek transcript %q: %w", fs.path, err)
	}

	chunk, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read transcript %q: %w", fs.path, err)
	}

	lastNL := bytes.LastIndexByte(chunk, '\n')
	if lastNL < 0 {
		return nil, nil
	}

	complete := chunk[:lastNL+1]
	fs.offset += int64(lastNL + 1)

	var events []ParsedEvent
	for _, rawLine := range bytes.Split(complete, []byte{'\n'}) {
		trimmed := bytes.TrimSpace(rawLine)
		if len(trimmed) == 0 {
			continue
		}
		ev, err := ClassifyLine(fs.convID, trimmed)
		if err != nil {
			continue
		}
		events = append(events, ev)
	}
	return events, nil
}

func openFileSharedRead(path string) (*os.File, error) {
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

func isNotExistErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, windows.ERROR_FILE_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_PATH_NOT_FOUND)
}
