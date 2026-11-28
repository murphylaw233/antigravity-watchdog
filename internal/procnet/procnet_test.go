package procnet

import (
	"encoding/binary"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestFindLanguageServerAndChurn(t *testing.T) {
	// 1. ValidateServerCandidate rejects spoofed paths and non-Antigravity parent processes.
	cases := []struct {
		name       string
		exePath    string
		parentName string
		want       bool
	}{
		{
			name:       "valid_user_install",
			exePath:    `C:\Users\alice\AppData\Local\Programs\Antigravity\resources\app\extensions\antigravity\bin\language_server.exe`,
			parentName: `Antigravity.exe`,
			want:       true,
		},
		{
			name:       "valid_x64_name_case_insensitive_parent",
			exePath:    `C:\Program Files\Antigravity\resources\app\language_server_windows_x64.exe`,
			parentName: `antigravity.exe`,
			want:       true,
		},
		{
			name:       "valid_full_parent_path",
			exePath:    `D:\Apps\Antigravity\bin\language_server.exe`,
			parentName: `D:\Apps\Antigravity\Antigravity.exe`,
			want:       true,
		},
		{
			name:       "reject_spoofed_temp_path",
			exePath:    `C:\Temp\language_server.exe`,
			parentName: `Antigravity.exe`,
			want:       false,
		},
		{
			name:       "reject_spoofed_filename_only",
			exePath:    `C:\Temp\antigravity_language_server.exe`,
			parentName: `Antigravity.exe`,
			want:       false,
		},
		{
			name:       "reject_non_antigravity_parent",
			exePath:    `C:\Users\alice\AppData\Local\Programs\Antigravity\resources\app\language_server.exe`,
			parentName: `powershell.exe`,
			want:       false,
		},
		{
			name:       "reject_empty_parent",
			exePath:    `C:\Program Files\Antigravity\language_server.exe`,
			parentName: ``,
			want:       false,
		},
		{
			name:       "reject_wrong_exe_name",
			exePath:    `C:\Program Files\Antigravity\helper.exe`,
			parentName: `Antigravity.exe`,
			want:       false,
		},
		{
			name:       "reject_relative_path",
			exePath:    `Antigravity\language_server.exe`,
			parentName: `Antigravity.exe`,
			want:       false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ValidateServerCandidate(tc.exePath, tc.parentName)
			if got != tc.want {
				t.Fatalf("ValidateServerCandidate(%q, %q) = %v, want %v", tc.exePath, tc.parentName, got, tc.want)
			}
		})
	}

	// 2. ChurnTracker: 4 newly observed distinct (localPort, remoteIP, 443) connections within 30s -> 4.
	ct := NewChurnTracker(30 * time.Second)
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)

	remoteIP := uint32(0x010012C6) // 198.18.0.1 in network byte order
	c1 := TCPEntry{LocalAddr: 0x6401A8C0, LocalPort: 50001, RemoteAddr: remoteIP, RemotePort: 443, State: TCPStateEstab, OwningPID: 4242}
	c2 := TCPEntry{LocalAddr: 0x6401A8C0, LocalPort: 50002, RemoteAddr: remoteIP, RemotePort: 443, State: TCPStateEstab, OwningPID: 4242}
	c3 := TCPEntry{LocalAddr: 0x6401A8C0, LocalPort: 50003, RemoteAddr: remoteIP, RemotePort: 443, State: TCPStateSynSent, OwningPID: 4242}
	c4 := TCPEntry{LocalAddr: 0x6401A8C0, LocalPort: 50004, RemoteAddr: remoteIP, RemotePort: 443, State: TCPStateSynSent, OwningPID: 4242}

	if got := ct.Observe([]TCPEntry{c1}, t0); got != 1 {
		t.Fatalf("t0 churn = %d, want 1", got)
	}
	if got := ct.Observe([]TCPEntry{c1, c2}, t0.Add(5*time.Second)); got != 2 {
		t.Fatalf("t0+5s churn = %d, want 2", got)
	}
	if got := ct.Observe([]TCPEntry{c1, c2, c3}, t0.Add(10*time.Second)); got != 3 {
		t.Fatalf("t0+10s churn = %d, want 3", got)
	}
	if got := ct.Observe([]TCPEntry{c2, c3, c4}, t0.Add(15*time.Second)); got != 4 {
		t.Fatalf("t0+15s churn = %d, want 4", got)
	}
	// Observing unchanged active connections does not inflate count.
	if got := ct.Observe([]TCPEntry{c2, c3, c4}, t0.Add(20*time.Second)); got != 4 {
		t.Fatalf("t0+20s churn = %d, want 4", got)
	}
	// After 30s passes, c1 ages out leaving 3; long-lived c2 does NOT re-count when it ages out.
	if got := ct.Observe([]TCPEntry{c2, c3, c4}, t0.Add(31*time.Second)); got != 3 {
		t.Fatalf("t0+31s churn = %d, want 3", got)
	}
	if got := ct.Observe([]TCPEntry{c2, c3, c4}, t0.Add(36*time.Second)); got != 2 {
		t.Fatalf("t0+36s churn = %d, want 2", got)
	}

	// Zero-value ChurnTracker must be safe with 30s default window.
	var zeroCT ChurnTracker
	if got := zeroCT.Observe([]TCPEntry{c1, c2}, t0); got != 2 {
		t.Fatalf("zero-value ChurnTracker observe = %d, want 2", got)
	}

	// 3. Binary MIB_TCPTABLE_OWNER_PID parsing + loopback/0.0.0.0/PID filtering.
	t.Run("binary_table_parse_and_filter", func(t *testing.T) {
		rawRows := []mibTCPRowOwnerPID{
			{ // Loopback 127.0.0.1 -> 127.0.0.1 (must be excluded)
				dwState:      TCPStateEstab,
				dwLocalAddr:  0x0100007F,
				dwLocalPort:  HostPortToNetwork(50100),
				dwRemoteAddr: 0x0100007F,
				dwRemotePort: HostPortToNetwork(8080),
				dwOwningPid:  4242,
			},
			{ // Listening socket remote 0.0.0.0 (must be excluded)
				dwState:      TCPStateListen,
				dwLocalAddr:  0x00000000,
				dwLocalPort:  HostPortToNetwork(8080),
				dwRemoteAddr: 0x00000000,
				dwRemotePort: 0,
				dwOwningPid:  4242,
			},
			{ // Non-loopback external socket for PID 4242 (must be included)
				dwState:      TCPStateEstab,
				dwLocalAddr:  0x6401A8C0,
				dwLocalPort:  HostPortToNetwork(50101),
				dwRemoteAddr: 0x010012C6,
				dwRemotePort: HostPortToNetwork(443),
				dwOwningPid:  4242,
			},
			{ // Non-loopback external socket for other PID 9999 (excluded when pid=4242)
				dwState:      TCPStateSynSent,
				dwLocalAddr:  0x6401A8C0,
				dwLocalPort:  HostPortToNetwork(50102),
				dwRemoteAddr: 0x08080808,
				dwRemotePort: HostPortToNetwork(443),
				dwOwningPid:  9999,
			},
		}

		buf := make([]byte, 4+len(rawRows)*int(unsafe.Sizeof(mibTCPRowOwnerPID{})))
		binary.LittleEndian.PutUint32(buf[0:4], uint32(len(rawRows)))
		for i, r := range rawRows {
			off := 4 + i*int(unsafe.Sizeof(mibTCPRowOwnerPID{}))
			binary.LittleEndian.PutUint32(buf[off+0:off+4], r.dwState)
			binary.LittleEndian.PutUint32(buf[off+4:off+8], r.dwLocalAddr)
			binary.LittleEndian.PutUint32(buf[off+8:off+12], r.dwLocalPort)
			binary.LittleEndian.PutUint32(buf[off+12:off+16], r.dwRemoteAddr)
			binary.LittleEndian.PutUint32(buf[off+16:off+20], r.dwRemotePort)
			binary.LittleEndian.PutUint32(buf[off+20:off+24], r.dwOwningPid)
		}

		parsed, err := parseTCP4Table(buf)
		if err != nil {
			t.Fatalf("parseTCP4Table failed: %v", err)
		}
		if len(parsed) != len(rawRows) {
			t.Fatalf("expected %d parsed rows, got %d", len(rawRows), len(parsed))
		}

		filtered4242 := filterNonLoopbackTCP4(parsed, 4242)
		if len(filtered4242) != 1 {
			t.Fatalf("expected 1 non-loopback row for PID 4242, got %+v", filtered4242)
		}
		if filtered4242[0].LocalPort != 50101 || filtered4242[0].RemotePort != 443 || filtered4242[0].RemoteIP() != "198.18.0.1" {
			t.Fatalf("unexpected filtered row: %+v", filtered4242[0])
		}

		filteredAll := filterNonLoopbackTCP4(parsed, 0)
		if len(filteredAll) != 2 {
			t.Fatalf("expected 2 non-loopback rows across all PIDs, got %+v", filteredAll)
		}
	})

	// 4. Real Windows TCP4 table enumeration: ListNonLoopbackTCP4 excludes 127.0.0.0/8 and 0.0.0.0.
	t.Run("live_tcp4_table", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen loopback: %v", err)
		}
		defer ln.Close()

		accepted := make(chan net.Conn, 1)
		go func() {
			conn, err := ln.Accept()
			if err == nil {
				accepted <- conn
			}
		}()

		clientConn, err := net.Dial("tcp4", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial loopback: %v", err)
		}
		defer clientConn.Close()
		serverConn := <-accepted
		defer serverConn.Close()

		clientAddr := clientConn.LocalAddr().(*net.TCPAddr)
		listenAddr := ln.Addr().(*net.TCPAddr)
		selfPID := uint32(os.Getpid())

		rawRows, err := getExtendedTCP4Table()
		if err != nil {
			if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				t.Skipf("GetExtendedTcpTable denied under restricted sandbox token (%v); run outside Low-IL sandbox to verify live kernel TCP table", err)
			}
			t.Fatalf("getExtendedTCP4Table failed: %v", err)
		}
		foundLoopbackInRaw := false
		for _, row := range rawRows {
			if row.OwningPID == selfPID &&
				row.LocalPort == uint16(clientAddr.Port) &&
				row.RemotePort == uint16(listenAddr.Port) &&
				FormatIPv4(row.LocalAddr) == "127.0.0.1" &&
				FormatIPv4(row.RemoteAddr) == "127.0.0.1" {
				foundLoopbackInRaw = true
				break
			}
		}
		if !foundLoopbackInRaw {
			t.Fatalf("expected raw TCP table to contain test loopback socket (%d -> %d) for PID %d",
				clientAddr.Port, listenAddr.Port, selfPID)
		}

		entries, err := ListNonLoopbackTCP4(0)
		if err != nil {
			t.Fatalf("ListNonLoopbackTCP4(0) failed: %v", err)
		}
		for _, e := range entries {
			if IsLoopbackIPv4(e.LocalAddr) || IsLoopbackIPv4(e.RemoteAddr) || e.RemoteAddr == 0 {
				t.Fatalf("ListNonLoopbackTCP4 leaked excluded address: local=%s remote=%s",
					FormatIPv4(e.LocalAddr), FormatIPv4(e.RemoteAddr))
			}
		}

		selfEntries, err := ListNonLoopbackTCP4(selfPID)
		if err != nil {
			t.Fatalf("ListNonLoopbackTCP4(selfPID) failed: %v", err)
		}
		for _, e := range selfEntries {
			if e.OwningPID != selfPID {
				t.Fatalf("ListNonLoopbackTCP4(selfPID) returned entry for wrong PID %d", e.OwningPID)
			}
			if e.LocalPort == uint16(clientAddr.Port) && e.RemotePort == uint16(listenAddr.Port) {
				t.Fatal("ListNonLoopbackTCP4 must filter out 127.0.0.1 loopback test socket")
			}
		}
	})
}

func TestFindLanguageServerSnapshotAndQuerySelf(t *testing.T) {
	procs, err := FindLanguageServer("definitely_nonexistent_server_binary_12345.exe")
	if err != nil {
		t.Fatalf("FindLanguageServer failed: %v", err)
	}
	if len(procs) != 0 {
		t.Fatalf("expected 0 processes for nonexistent name, got %+v", procs)
	}

	exePath, err := queryProcessImagePath(uint32(os.Getpid()))
	if err != nil {
		t.Fatalf("queryProcessImagePath(self) failed: %v", err)
	}
	if !strings.HasSuffix(strings.ToLower(exePath), ".exe") {
		t.Fatalf("expected .exe image path for self, got %q", exePath)
	}
}

func TestTCPHelpersAndDeleteTCPRowLayout(t *testing.T) {
	if unsafe.Sizeof(mibTCPRow{}) != 20 {
		t.Fatalf("unexpected mibTCPRow size: %d, want 20", unsafe.Sizeof(mibTCPRow{}))
	}
	if unsafe.Sizeof(mibTCPRowOwnerPID{}) != 24 {
		t.Fatalf("unexpected mibTCPRowOwnerPID size: %d, want 24", unsafe.Sizeof(mibTCPRowOwnerPID{}))
	}

	for _, port := range []uint16{80, 443, 8080, 54321, 65535} {
		raw := HostPortToNetwork(port)
		if got := NetworkPortToHost(raw); got != port {
			t.Fatalf("port round-trip mismatch for %d: raw=0x%08x got=%d", port, raw, got)
		}
	}
	if got := NetworkPortToHost(0x0000BB01); got != 443 {
		t.Fatalf("NetworkPortToHost(0x0000BB01) = %d, want 443", got)
	}
	if got := FormatIPv4(0x0100007F); got != "127.0.0.1" {
		t.Fatalf("FormatIPv4(0x0100007F) = %q, want 127.0.0.1", got)
	}
	if got := FormatIPv4(0x010012C6); got != "198.18.0.1" {
		t.Fatalf("FormatIPv4(0x010012C6) = %q, want 198.18.0.1", got)
	}

	entry := TCPEntry{
		LocalAddr:  0x6401A8C0,
		LocalPort:  54321,
		RemoteAddr: 0x010012C6,
		RemotePort: 443,
		State:      TCPStateEstab,
		OwningPID:  777,
	}

	var captured mibTCPRow
	err := deleteTCPConnectionWith(entry, func(row *mibTCPRow) error {
		captured = *row
		return nil
	})
	if err != nil {
		t.Fatalf("deleteTCPConnectionWith failed: %v", err)
	}
	if captured.dwState != TCPStateDeleteTCB {
		t.Fatalf("expected dwState=%d (MIB_TCP_STATE_DELETE_TCB), got %d", TCPStateDeleteTCB, captured.dwState)
	}
	if captured.dwLocalAddr != entry.LocalAddr || captured.dwRemoteAddr != entry.RemoteAddr {
		t.Fatalf("unexpected addr fields in MIB_TCPROW: %+v", captured)
	}
	if captured.dwLocalPort != HostPortToNetwork(54321) || captured.dwRemotePort != HostPortToNetwork(443) {
		t.Fatalf("unexpected port fields in MIB_TCPROW: %+v", captured)
	}
}
