package main

import (
	"io"
	"os"
	"strings"
	"time"

	"github.com/murphylaw233/antigravity-watchdog/internal/hookclient"
	"github.com/murphylaw233/antigravity-watchdog/internal/ipc"
)

const (
	defaultStatePath = `C:\ProgramData\AntigravityWatchdog\state.json`
	hookTimeout      = 300 * time.Millisecond
)

func main() {
	statePath := defaultStatePath
	if v := strings.TrimSpace(os.Getenv("AG_WATCHDOG_STATE")); v != "" {
		statePath = v
	}
	pipeName := ipc.PipeName
	if v := strings.TrimSpace(os.Getenv("AG_WATCHDOG_PIPE")); v != "" {
		pipeName = v
	}

	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--state" && i+1 < len(args):
			statePath = args[i+1]
			i++
		case strings.HasPrefix(arg, "--state="):
			statePath = strings.TrimPrefix(arg, "--state=")
		case arg == "--pipe" && i+1 < len(args):
			pipeName = args[i+1]
			i++
		case strings.HasPrefix(arg, "--pipe="):
			pipeName = strings.TrimPrefix(arg, "--pipe=")
		}
	}

	stdin, err := io.ReadAll(os.Stdin)
	if err != nil {
		_, _ = os.Stdout.Write([]byte("{}\n"))
		return
	}

	out := hookclient.Process(stdin, statePath, pipeName, hookTimeout)
	out = append(out, '\n')
	_, _ = os.Stdout.Write(out)
}
