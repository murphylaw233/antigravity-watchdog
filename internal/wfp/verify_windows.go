//go:build windows

package wfp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/murphylaw233/antigravity-watchdog/internal/procnet"
)

const (
	probeSubcommandArg   = "_wfp-probe-target"
	probeDialTimeout     = 1500 * time.Millisecond
	probeBlockedTimeout  = 800 * time.Millisecond
	probeRecoveryWindow  = 1 * time.Second
	probeRecoveryStep    = 50 * time.Millisecond
	probeDeadCheckWindow = 500 * time.Millisecond
)

var externalFallbackEndpoints = []string{
	"1.1.1.1:443",
	"223.5.5.5:443",
	"8.8.8.8:443",
}

// RunVerifySelfTest verifies the dynamic WFP non-loopback gate and SetTcpEntry termination
// safely using a disposable child `_wfp-probe-target` process without affecting real
// Antigravity.exe or language_server.exe processes.
func RunVerifySelfTest(exeSelf string) error {
	resolvedExe := strings.TrimSpace(exeSelf)
	if resolvedExe == "" {
		var err error
		resolvedExe, err = os.Executable()
		if err != nil {
			return fmt.Errorf("resolve self executable: %w", err)
		}
	}
	resolvedExe = filepath.Clean(resolvedExe)

	loopLn, err := startEchoListener("127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("start loopback echo listener: %w", err)
	}
	defer loopLn.Close()
	loopAddr := loopLn.Addr().String()

	extLn, extAddr, extIsEcho, err := resolveNonLoopbackTarget()
	if err != nil {
		return fmt.Errorf("resolve non-loopback verify target: %w", err)
	}
	if extLn != nil {
		defer extLn.Close()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, resolvedExe, probeSubcommandArg)
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("open probe stdin: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open probe stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start probe child: %w", err)
	}
	defer func() {
		_ = stdinPipe.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	childPID := uint32(cmd.Process.Pid)
	scanner := bufio.NewScanner(stdoutPipe)
	sendCmd := func(line string) (string, error) {
		if _, err := fmt.Fprintln(stdinPipe, line); err != nil {
			return "", fmt.Errorf("write probe command %q: %w (stderr=%q)", line, err, strings.TrimSpace(stderrBuf.String()))
		}
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return "", fmt.Errorf("read probe reply for %q: %w (stderr=%q)", line, err, strings.TrimSpace(stderrBuf.String()))
			}
			return "", fmt.Errorf("probe child exited unexpectedly on %q (stderr=%q)", line, strings.TrimSpace(stderrBuf.String()))
		}
		return scanner.Text(), nil
	}

	// Phase 1: Baseline connectivity (loopback + non-loopback established).
	if reply, err := sendCmd("OPEN_LOOPBACK " + loopAddr); err != nil || reply != "OK" {
		return fmt.Errorf("baseline loopback open failed: reply=%q err=%v", reply, err)
	}
	if reply, err := sendCmd("OPEN_EXTERNAL " + extAddr); err != nil || reply != "OK" {
		return fmt.Errorf("baseline non-loopback open (%s) failed: reply=%q err=%v", extAddr, reply, err)
	}
	if extIsEcho {
		if reply, err := sendCmd("PING_EXTERNAL"); err != nil || reply != "OK" {
			return fmt.Errorf("baseline non-loopback echo failed: reply=%q err=%v", reply, err)
		}
	}

	// Phase 2: Engage dynamic WFP gate targeting exeSelf and childPID only.
	gate := NewDynamicGate()
	defer func() {
		_ = gate.Disengage()
	}()

	killedTCP, err := gate.Engage(resolvedExe, []uint32{childPID})
	if err != nil {
		return fmt.Errorf("engage WFP gate: %w", err)
	}
	if !gate.Active() {
		return errors.New("WFP gate reported inactive immediately after Engage")
	}
	if killedTCP < 1 {
		return fmt.Errorf("expected SetTcpEntry to kill >=1 existing non-loopback connection for PID %d, killed=%d", childPID, killedTCP)
	}

	// Loopback must stay open and allow new loopback dials while gate is engaged.
	if reply, err := sendCmd("PING_LOOPBACK"); err != nil || reply != "OK" {
		return fmt.Errorf("existing loopback connection failed while gate active: reply=%q err=%v", reply, err)
	}
	if reply, err := sendCmd("DIAL_LOOPBACK " + loopAddr); err != nil || reply != "OK" {
		return fmt.Errorf("new loopback dial failed while gate active: reply=%q err=%v", reply, err)
	}

	// Existing non-loopback socket must be severed and no active non-loopback TCP sockets remain.
	if reply, err := sendCmd("CHECK_EXTERNAL_DEAD"); err != nil || reply != "DEAD" {
		return fmt.Errorf("existing non-loopback connection survived SetTcpEntry: reply=%q err=%v", reply, err)
	}
	if remaining, err := countActiveNonLoopbackTCP(childPID); err != nil {
		return fmt.Errorf("inspect child TCP table: %w", err)
	} else if remaining != 0 {
		return fmt.Errorf("child PID %d still has %d active non-loopback TCP sockets after sweep", childPID, remaining)
	}

	// New non-loopback outbound dials must fail immediately while gate is engaged.
	if reply, err := sendCmd("DIAL_EXTERNAL " + extAddr); err != nil || !strings.HasPrefix(reply, "ERR ") {
		return fmt.Errorf("new non-loopback dial unexpectedly succeeded while gate active: reply=%q err=%v", reply, err)
	}

	// Phase 3: Disengage gate and verify connectivity recovers within 1 second (zero BFE residue).
	if err := gate.Disengage(); err != nil {
		return fmt.Errorf("disengage WFP gate: %w", err)
	}
	if gate.Active() {
		return errors.New("WFP gate still reported active after Disengage")
	}

	deadline := time.Now().Add(probeRecoveryWindow)
	recovered := false
	var lastRecoveryReply string
	for {
		reply, err := sendCmd("DIAL_EXTERNAL " + extAddr)
		if err != nil {
			return fmt.Errorf("recovery probe command failed: %w", err)
		}
		if reply == "OK" {
			recovered = true
			break
		}
		lastRecoveryReply = reply
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(probeRecoveryStep)
	}
	if !recovered {
		return fmt.Errorf("non-loopback connectivity did not recover within %s after Disengage (last=%q)", probeRecoveryWindow, lastRecoveryReply)
	}

	_, _ = sendCmd("QUIT")
	return nil
}

// RunProbeTargetMain runs the child target loop for `ag-watchdog _wfp-probe-target`.
func RunProbeTargetMain() error {
	return serveProbeCommands(os.Stdin, os.Stdout)
}

func serveProbeCommands(in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	var loopConn net.Conn
	var extConn net.Conn
	defer func() {
		if loopConn != nil {
			_ = loopConn.Close()
		}
		if extConn != nil {
			_ = extConn.Close()
		}
	}()

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		cmd, arg, _ := strings.Cut(line, " ")
		switch cmd {
		case "OPEN_LOOPBACK":
			if loopConn != nil {
				_ = loopConn.Close()
				loopConn = nil
			}
			conn, err := dialAndEcho(arg, probeDialTimeout)
			if err != nil {
				fmt.Fprintf(out, "ERR %v\n", err)
				continue
			}
			loopConn = conn
			fmt.Fprintln(out, "OK")
		case "PING_LOOPBACK":
			if loopConn == nil {
				fmt.Fprintln(out, "ERR no loopback connection")
				continue
			}
			if err := pingEchoConn(loopConn, probeDialTimeout); err != nil {
				fmt.Fprintf(out, "ERR %v\n", err)
				continue
			}
			fmt.Fprintln(out, "OK")
		case "DIAL_LOOPBACK":
			conn, err := dialAndEcho(arg, probeDialTimeout)
			if err != nil {
				fmt.Fprintf(out, "ERR %v\n", err)
				continue
			}
			_ = conn.Close()
			fmt.Fprintln(out, "OK")
		case "OPEN_EXTERNAL":
			if extConn != nil {
				_ = extConn.Close()
				extConn = nil
			}
			conn, err := net.DialTimeout("tcp4", arg, probeDialTimeout)
			if err != nil {
				fmt.Fprintf(out, "ERR %v\n", err)
				continue
			}
			extConn = conn
			fmt.Fprintln(out, "OK")
		case "PING_EXTERNAL":
			if extConn == nil {
				fmt.Fprintln(out, "ERR no external connection")
				continue
			}
			if err := pingEchoConn(extConn, probeDialTimeout); err != nil {
				fmt.Fprintf(out, "ERR %v\n", err)
				continue
			}
			fmt.Fprintln(out, "OK")
		case "CHECK_EXTERNAL_DEAD":
			if extConn == nil {
				fmt.Fprintln(out, "DEAD")
				continue
			}
			dead := isConnDead(extConn, probeDeadCheckWindow)
			_ = extConn.Close()
			extConn = nil
			if dead {
				fmt.Fprintln(out, "DEAD")
			} else {
				fmt.Fprintln(out, "ALIVE")
			}
		case "DIAL_EXTERNAL":
			conn, err := net.DialTimeout("tcp4", arg, probeBlockedTimeout)
			if err != nil {
				fmt.Fprintf(out, "ERR %v\n", err)
				continue
			}
			_ = conn.Close()
			fmt.Fprintln(out, "OK")
		case "QUIT":
			fmt.Fprintln(out, "OK")
			return nil
		default:
			fmt.Fprintf(out, "ERR unknown command %q\n", cmd)
		}
	}
	return scanner.Err()
}

func startEchoListener(bindAddr string) (net.Listener, error) {
	ln, err := net.Listen("tcp4", bindAddr)
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()
	return ln, nil
}

func dialAndEcho(addr string, timeout time.Duration) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp4", addr, timeout)
	if err != nil {
		return nil, err
	}
	if err := pingEchoConn(conn, timeout); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func pingEchoConn(conn net.Conn, timeout time.Duration) error {
	_ = conn.SetDeadline(time.Now().Add(timeout))
	defer conn.SetDeadline(time.Time{})

	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		return err
	}
	buf := make([]byte, len("ping\n"))
	if _, err := io.ReadFull(conn, buf); err != nil {
		return err
	}
	if string(buf) != "ping\n" {
		return fmt.Errorf("unexpected echo %q", string(buf))
	}
	return nil
}

func isConnDead(conn net.Conn, timeout time.Duration) bool {
	_ = conn.SetDeadline(time.Now().Add(timeout))
	defer conn.SetDeadline(time.Time{})

	if _, err := io.WriteString(conn, "deadcheck\n"); err != nil {
		return true
	}
	buf := make([]byte, 32)
	_, err := conn.Read(buf)
	if err == nil {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	return true
}

func resolveNonLoopbackTarget() (net.Listener, string, bool, error) {
	for _, ip := range candidateNonLoopbackIPv4s() {
		ln, err := startEchoListener(net.JoinHostPort(ip.String(), "0"))
		if err != nil {
			continue
		}
		addr := ln.Addr().String()
		conn, err := dialAndEcho(addr, 500*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return ln, addr, true, nil
		}
		_ = ln.Close()
	}

	for _, addr := range externalFallbackEndpoints {
		conn, err := net.DialTimeout("tcp4", addr, probeDialTimeout)
		if err == nil {
			_ = conn.Close()
			return nil, addr, false, nil
		}
	}

	return nil, "", false, errors.New("no reachable non-loopback IPv4 listener or external :443 endpoint")
}

func candidateNonLoopbackIPv4s() []net.IP {
	var candidates []net.IP
	seen := make(map[string]struct{})
	add := func(ip net.IP) {
		v4 := ip.To4()
		if v4 == nil || v4.IsLoopback() || v4.IsUnspecified() {
			return
		}
		key := v4.String()
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, v4)
	}

	if udpConn, err := net.DialTimeout("udp4", "1.1.1.1:53", 200*time.Millisecond); err == nil {
		if udpAddr, ok := udpConn.LocalAddr().(*net.UDPAddr); ok {
			add(udpAddr.IP)
		}
		_ = udpConn.Close()
	}

	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, addr := range addrs {
				var ip net.IP
				switch v := addr.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				if ip == nil || ip.IsLinkLocalUnicast() {
					continue
				}
				add(ip)
			}
		}
	}

	return candidates
}

func countActiveNonLoopbackTCP(pid uint32) (int, error) {
	entries, err := procnet.ListNonLoopbackTCP4(pid)
	if err != nil {
		return 0, err
	}
	active := 0
	for _, entry := range entries {
		if isKillableTCPState(entry.State) {
			active++
		}
	}
	return active, nil
}
