//go:build windows

package procnet

import (
	"fmt"
	"net/netip"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	tcpTableOwnerPIDAll = 5
	defaultChurnWindow  = 30 * time.Second

	// MIB_TCP_STATE values from Windows tcpmib.h.
	TCPStateClosed    uint32 = 1
	TCPStateListen    uint32 = 2
	TCPStateSynSent   uint32 = 3
	TCPStateSynRcvd   uint32 = 4
	TCPStateEstab     uint32 = 5
	TCPStateFinWait1  uint32 = 6
	TCPStateFinWait2  uint32 = 7
	TCPStateCloseWait uint32 = 8
	TCPStateClosing   uint32 = 9
	TCPStateLastAck   uint32 = 10
	TCPStateTimeWait  uint32 = 11
	TCPStateDeleteTCB uint32 = 12
)

var (
	modIphlpapi             = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = modIphlpapi.NewProc("GetExtendedTcpTable")
	procSetTcpEntry         = modIphlpapi.NewProc("SetTcpEntry")
)

type mibTCPRowOwnerPID struct {
	dwState      uint32
	dwLocalAddr  uint32
	dwLocalPort  uint32
	dwRemoteAddr uint32
	dwRemotePort uint32
	dwOwningPid  uint32
}

type mibTCPRow struct {
	dwState      uint32
	dwLocalAddr  uint32
	dwLocalPort  uint32
	dwRemoteAddr uint32
	dwRemotePort uint32
}

// TCPEntry represents one IPv4 TCP socket row returned by GetExtendedTcpTable.
// LocalAddr and RemoteAddr retain Windows network-byte-order DWORD representation
// so DeleteTCPConnection can reconstruct MIB_TCPROW without loss.
type TCPEntry struct {
	LocalAddr  uint32
	LocalPort  uint16
	RemoteAddr uint32
	RemotePort uint16
	State      uint32
	OwningPID  uint32
}

// LocalIP formats LocalAddr as dotted-quad IPv4 string.
func (e TCPEntry) LocalIP() string {
	return FormatIPv4(e.LocalAddr)
}

// RemoteIP formats RemoteAddr as dotted-quad IPv4 string.
func (e TCPEntry) RemoteIP() string {
	return FormatIPv4(e.RemoteAddr)
}

// NetworkPortToHost converts a Windows MIB_TCPROW network-byte-order port DWORD
// into a host-byte-order uint16 port number.
func NetworkPortToHost(rawPort uint32) uint16 {
	p := uint16(rawPort)
	return (p >> 8) | (p << 8)
}

// HostPortToNetwork converts a host-byte-order uint16 port number into a
// Windows MIB_TCPROW network-byte-order port DWORD.
func HostPortToNetwork(port uint16) uint32 {
	return uint32((port >> 8) | (port << 8))
}

// FormatIPv4 formats a Windows network-byte-order IPv4 DWORD as a dotted-quad string.
func FormatIPv4(addr uint32) string {
	b := [4]byte{
		byte(addr),
		byte(addr >> 8),
		byte(addr >> 16),
		byte(addr >> 24),
	}
	return netip.AddrFrom4(b).String()
}

// IsLoopbackIPv4 reports whether a Windows network-byte-order IPv4 DWORD lies in 127.0.0.0/8.
func IsLoopbackIPv4(addr uint32) bool {
	return byte(addr) == 127
}

// ListNonLoopbackTCP4 lists IPv4 TCP connections from iphlpapi.dll GetExtendedTcpTable,
// optionally filtered to pid (when pid != 0), excluding 127.0.0.0/8 loopback and 0.0.0.0 remote addresses.
func ListNonLoopbackTCP4(pid uint32) ([]TCPEntry, error) {
	rows, err := getExtendedTCP4Table()
	if err != nil {
		return nil, err
	}
	return filterNonLoopbackTCP4(rows, pid), nil
}

func filterNonLoopbackTCP4(rows []TCPEntry, pid uint32) []TCPEntry {
	out := make([]TCPEntry, 0, len(rows))
	for _, row := range rows {
		if pid != 0 && row.OwningPID != pid {
			continue
		}
		if row.RemoteAddr == 0 || IsLoopbackIPv4(row.LocalAddr) || IsLoopbackIPv4(row.RemoteAddr) {
			continue
		}
		out = append(out, row)
	}
	return out
}

func getExtendedTCP4Table() ([]TCPEntry, error) {
	size := uint32(16 * 1024)
	for attempt := 0; attempt < 6; attempt++ {
		buf := make([]byte, size)
		r1, _, _ := procGetExtendedTcpTable.Call(
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(unsafe.Pointer(&size)),
			0, // bOrder = FALSE
			uintptr(windows.AF_INET),
			uintptr(tcpTableOwnerPIDAll),
			0,
		)
		if r1 == 0 {
			return parseTCP4Table(buf)
		}
		if windows.Errno(r1) != windows.ERROR_INSUFFICIENT_BUFFER {
			return nil, fmt.Errorf("GetExtendedTcpTable: %w", windows.Errno(r1))
		}
		if size < 4 {
			size = 16 * 1024
		}
	}
	return nil, fmt.Errorf("GetExtendedTcpTable exceeded resize attempts")
}

func parseTCP4Table(buf []byte) ([]TCPEntry, error) {
	if len(buf) < 4 {
		return nil, fmt.Errorf("tcp table buffer too short: %d", len(buf))
	}
	numEntries := *(*uint32)(unsafe.Pointer(&buf[0]))
	rowSize := unsafe.Sizeof(mibTCPRowOwnerPID{})
	needed := 4 + uint64(numEntries)*uint64(rowSize)
	if uint64(len(buf)) < needed {
		return nil, fmt.Errorf("tcp table truncated: have %d bytes, need %d", len(buf), needed)
	}

	entries := make([]TCPEntry, 0, numEntries)
	basePtr := unsafe.Add(unsafe.Pointer(&buf[0]), 4)
	rows := unsafe.Slice((*mibTCPRowOwnerPID)(basePtr), numEntries)
	for _, r := range rows {
		entries = append(entries, TCPEntry{
			LocalAddr:  r.dwLocalAddr,
			LocalPort:  NetworkPortToHost(r.dwLocalPort),
			RemoteAddr: r.dwRemoteAddr,
			RemotePort: NetworkPortToHost(r.dwRemotePort),
			State:      r.dwState,
			OwningPID:  r.dwOwningPid,
		})
	}
	return entries, nil
}

// DeleteTCPConnection terminates an active IPv4 TCP connection via iphlpapi.dll SetTcpEntry
// using MIB_TCP_STATE_DELETE_TCB (12).
func DeleteTCPConnection(entry TCPEntry) error {
	return deleteTCPConnectionWith(entry, callSetTcpEntry)
}

func deleteTCPConnectionWith(entry TCPEntry, fn func(*mibTCPRow) error) error {
	row := mibTCPRow{
		dwState:      TCPStateDeleteTCB,
		dwLocalAddr:  entry.LocalAddr,
		dwLocalPort:  HostPortToNetwork(entry.LocalPort),
		dwRemoteAddr: entry.RemoteAddr,
		dwRemotePort: HostPortToNetwork(entry.RemotePort),
	}
	return fn(&row)
}

func callSetTcpEntry(row *mibTCPRow) error {
	r1, _, _ := procSetTcpEntry.Call(uintptr(unsafe.Pointer(row)))
	if r1 != 0 {
		return fmt.Errorf("SetTcpEntry: %w", windows.Errno(r1))
	}
	return nil
}

type connTuple struct {
	localPort  uint16
	remoteAddr uint32
	remotePort uint16
}

// ChurnTracker counts newly observed distinct (localPort, remoteIP, remotePort)
// connections across a sliding time window (default 30s). Zero value is ready to use.
type ChurnTracker struct {
	mu         sync.Mutex
	window     time.Duration
	active     map[connTuple]struct{}
	windowSeen map[connTuple]time.Time
}

// NewChurnTracker creates a ChurnTracker with the specified sliding window (defaults to 30s if <= 0).
func NewChurnTracker(window time.Duration) *ChurnTracker {
	if window <= 0 {
		window = defaultChurnWindow
	}
	return &ChurnTracker{
		window:     window,
		active:     make(map[connTuple]struct{}),
		windowSeen: make(map[connTuple]time.Time),
	}
}

// Observe ingests the current TCP socket snapshot at time now and returns how many
// distinct newly observed (localPort, remoteIP, remotePort) connections occurred within the window.
func (c *ChurnTracker) Observe(entries []TCPEntry, now time.Time) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.window <= 0 {
		c.window = defaultChurnWindow
	}
	if c.active == nil {
		c.active = make(map[connTuple]struct{})
	}
	if c.windowSeen == nil {
		c.windowSeen = make(map[connTuple]time.Time)
	}
	if now.IsZero() {
		now = time.Now()
	}

	cutoff := now.Add(-c.window)
	for tup, seenAt := range c.windowSeen {
		if seenAt.Before(cutoff) {
			delete(c.windowSeen, tup)
		}
	}

	nextActive := make(map[connTuple]struct{}, len(entries))
	for _, entry := range entries {
		tup := connTuple{
			localPort:  entry.LocalPort,
			remoteAddr: entry.RemoteAddr,
			remotePort: entry.RemotePort,
		}
		nextActive[tup] = struct{}{}
		if _, alreadyActive := c.active[tup]; !alreadyActive {
			c.windowSeen[tup] = now
		}
	}
	c.active = nextActive

	return len(c.windowSeen)
}
