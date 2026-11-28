//go:build windows

package ui

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/murphylaw233/antigravity-watchdog/internal/config"
	"github.com/murphylaw233/antigravity-watchdog/internal/engine"
	"github.com/murphylaw233/antigravity-watchdog/internal/install"
	"github.com/murphylaw233/antigravity-watchdog/internal/ipc"
	"golang.org/x/sys/windows/svc"
)

const (
	// DefaultDataDir is the canonical ProgramData directory for Watchdog state, logs, and incidents.
	DefaultDataDir = install.DefaultDataDir

	coordinatorTickInterval = 1 * time.Second
	maxConcurrentTicks      = 2
)

// DefaultConfigPath is the canonical Watchdog configuration file path.
var DefaultConfigPath = filepath.Join(DefaultDataDir, "config.json")

// serviceLogNotifier records Coordinator toast notifications to logs\watchdog.log
// when running headless in Session 0 where desktop toast UI lives in the user-session tray.
type serviceLogNotifier struct {
	mu      sync.Mutex
	logPath string
}

func newServiceLogNotifier(dataDir string) *serviceLogNotifier {
	return &serviceLogNotifier{
		logPath: filepath.Join(dataDir, "logs", "watchdog.log"),
	}
}

func (n *serviceLogNotifier) NotifyToast(level, title, body string) {
	if n == nil || strings.TrimSpace(n.logPath) == "" {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(n.logPath), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(n.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()

	line := fmt.Sprintf(
		"%s [TOAST/%s] %s: %s\n",
		time.Now().UTC().Format(time.RFC3339),
		strings.ToUpper(strings.TrimSpace(level)),
		strings.TrimSpace(title),
		strings.TrimSpace(body),
	)
	_, _ = f.WriteString(line)
}

type coordinatorHost struct {
	coord    *engine.Coordinator
	listener net.Listener
	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func startCoordinatorHost(cfg config.Config, dataDir, pipeName string, notifier engine.Notifier) (*coordinatorHost, error) {
	resolvedDir := strings.TrimSpace(dataDir)
	if resolvedDir == "" {
		resolvedDir = DefaultDataDir
	}
	resolvedPipe := strings.TrimSpace(pipeName)
	if resolvedPipe == "" {
		resolvedPipe = ipc.PipeName
	}

	for _, sub := range []string{
		resolvedDir,
		filepath.Join(resolvedDir, "incidents"),
		filepath.Join(resolvedDir, "logs"),
	} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			return nil, fmt.Errorf("create directory %q: %w", sub, err)
		}
	}

	coord, err := engine.NewCoordinator(cfg, resolvedDir, engine.CoordinatorDeps{
		Notifier: notifier,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize coordinator: %w", err)
	}

	ln, err := ipc.ListenOn(resolvedPipe, ipc.BuildPipeSDDL(cfg.UserSID), coord.HandleIPC)
	if err != nil {
		_ = coord.Close()
		return nil, fmt.Errorf("start IPC pipe %q: %w", resolvedPipe, err)
	}

	host := &coordinatorHost{
		coord:    coord,
		listener: ln,
		stopCh:   make(chan struct{}),
	}
	host.startTickLoop()
	return host, nil
}

func (h *coordinatorHost) startTickLoop() {
	sem := make(chan struct{}, maxConcurrentTicks)
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		ticker := time.NewTicker(coordinatorTickInterval)
		defer ticker.Stop()

		for {
			select {
			case <-h.stopCh:
				return
			case <-ticker.C:
				select {
				case sem <- struct{}{}:
					h.wg.Add(1)
					go func() {
						defer h.wg.Done()
						defer func() { <-sem }()
						h.coord.Tick(time.Now().UTC())
					}()
				default:
					// Bounded ticks prevent goroutine accumulation if a fallback probe is stalled.
				}
			}
		}
	}()
}

func (h *coordinatorHost) Shutdown() error {
	if h == nil {
		return nil
	}
	var errs []error
	h.stopOnce.Do(func() {
		close(h.stopCh)
		if h.listener != nil {
			if err := h.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				errs = append(errs, fmt.Errorf("close IPC listener: %w", err))
			}
		}
		h.wg.Wait()
		if h.coord != nil {
			if err := h.coord.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close coordinator: %w", err))
			}
		}
	})
	return errors.Join(errs...)
}

type watchdogServiceHandler struct {
	cfg      config.Config
	dataDir  string
	pipeName string

	mu       sync.Mutex
	startErr error
}

func (h *watchdogServiceHandler) setStartErr(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.startErr = err
}

func (h *watchdogServiceHandler) getStartErr() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.startErr
}

func (h *watchdogServiceHandler) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const acceptedCmds = svc.AcceptStop | svc.AcceptShutdown

	changes <- svc.Status{State: svc.StartPending}

	notifier := newServiceLogNotifier(h.dataDir)
	host, err := startCoordinatorHost(h.cfg, h.dataDir, h.pipeName, notifier)
	if err != nil {
		notifier.NotifyToast(engine.ToastLevelCritical, "Watchdog Service Startup Failed", err.Error())
		h.setStartErr(err)
		changes <- svc.Status{State: svc.Stopped}
		return true, 1
	}

	changes <- svc.Status{State: svc.Running, Accepts: acceptedCmds}

	for c := range r {
		switch c.Cmd {
		case svc.Interrogate:
			changes <- c.CurrentStatus
		case svc.Stop, svc.Shutdown:
			changes <- svc.Status{State: svc.StopPending}
			if stopErr := host.Shutdown(); stopErr != nil {
				notifier.NotifyToast(engine.ToastLevelWarn, "Watchdog Service Shutdown Warning", stopErr.Error())
			}
			changes <- svc.Status{State: svc.Stopped}
			return false, 0
		default:
		}
	}

	_ = host.Shutdown()
	changes <- svc.Status{State: svc.Stopped}
	return false, 0
}

// RunService runs Watchdog as a headless Session 0 Windows Service under SCM.
func RunService(cfg config.Config) error {
	return RunServiceWithOptions(cfg, DefaultDataDir, ipc.PipeName)
}

// RunServiceWithOptions runs Watchdog as a Windows Service using custom dataDir and pipeName.
func RunServiceWithOptions(cfg config.Config, dataDir, pipeName string) error {
	resolvedDir := strings.TrimSpace(dataDir)
	if resolvedDir == "" {
		resolvedDir = DefaultDataDir
	}
	resolvedPipe := strings.TrimSpace(pipeName)
	if resolvedPipe == "" {
		resolvedPipe = ipc.PipeName
	}

	handler := &watchdogServiceHandler{
		cfg:      cfg,
		dataDir:  resolvedDir,
		pipeName: resolvedPipe,
	}
	if err := svc.Run(install.ServiceName, handler); err != nil {
		return fmt.Errorf("run Windows service %q: %w", install.ServiceName, err)
	}
	return handler.getStartErr()
}

// RunStandalone runs Coordinator, the named pipe IPC server, and the live Tray UI
// in a single foreground elevated process (`ag-watchdog.exe run`).
func RunStandalone(cfg config.Config) error {
	return RunStandaloneWithOptions(cfg, DefaultDataDir, ipc.PipeName)
}

// RunStandaloneWithOptions runs standalone mode with custom dataDir and pipeName.
func RunStandaloneWithOptions(cfg config.Config, dataDir, pipeName string) error {
	resolvedDir := strings.TrimSpace(dataDir)
	if resolvedDir == "" {
		resolvedDir = DefaultDataDir
	}
	resolvedPipe := strings.TrimSpace(pipeName)
	if resolvedPipe == "" {
		resolvedPipe = ipc.PipeName
	}

	sink := newTrayToastSink(newServiceLogNotifier(resolvedDir))
	host, err := startCoordinatorHost(cfg, resolvedDir, resolvedPipe, sink)
	if err != nil {
		return err
	}
	defer func() {
		_ = host.Shutdown()
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	stopSignal := make(chan struct{})
	var stopOnce sync.Once
	triggerStop := func() {
		stopOnce.Do(func() {
			close(stopSignal)
		})
	}
	go func() {
		<-sigCh
		triggerStop()
	}()

	trayErr := runTrayWithOptions(trayOptions{
		cfg:           cfg,
		dataDir:       resolvedDir,
		pipeName:      resolvedPipe,
		directControl: host.coord.HandleIPC,
		toastSink:     sink,
		stopSignal:    stopSignal,
	})
	triggerStop()

	shutdownErr := host.Shutdown()
	return errors.Join(trayErr, shutdownErr)
}
