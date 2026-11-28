//go:build windows

package wfp

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/murphylaw233/antigravity-watchdog/internal/procnet"
	"golang.org/x/sys/windows"
)

const (
	wfpSublayerWeight            uint16 = 0x7FFF
	wfpFilterWeightLoopbackAllow uint64 = 10
	wfpFilterWeightAppBlock      uint64 = 5
)

var (
	modFwpuclnt                  = windows.NewLazySystemDLL("fwpuclnt.dll")
	procFwpmEngineOpen0          = modFwpuclnt.NewProc("FwpmEngineOpen0")
	procFwpmEngineClose0         = modFwpuclnt.NewProc("FwpmEngineClose0")
	procFwpmTransactionBegin0    = modFwpuclnt.NewProc("FwpmTransactionBegin0")
	procFwpmTransactionCommit0   = modFwpuclnt.NewProc("FwpmTransactionCommit0")
	procFwpmTransactionAbort0    = modFwpuclnt.NewProc("FwpmTransactionAbort0")
	procFwpmSubLayerAdd0         = modFwpuclnt.NewProc("FwpmSubLayerAdd0")
	procFwpmFilterAdd0           = modFwpuclnt.NewProc("FwpmFilterAdd0")
	procFwpmGetAppIdFromFileName = modFwpuclnt.NewProc("FwpmGetAppIdFromFileName0")
	procFwpmFreeMemory0          = modFwpuclnt.NewProc("FwpmFreeMemory0")
)

// FWP_BYTE_BLOB mirrors Win32 fwptypes.h FWP_BYTE_BLOB on amd64 (16 bytes).
type FWP_BYTE_BLOB struct {
	Size uint32
	_    [4]byte
	Data *byte
}

// FWP_V4_ADDR_AND_MASK mirrors Win32 fwptypes.h FWP_V4_ADDR_AND_MASK (8 bytes).
// Addr and Mask are in host byte order.
type FWP_V4_ADDR_AND_MASK struct {
	Addr uint32
	Mask uint32
}

// FWP_V6_ADDR_AND_MASK mirrors Win32 fwptypes.h FWP_V6_ADDR_AND_MASK (17 bytes).
type FWP_V6_ADDR_AND_MASK struct {
	Addr         [16]byte
	PrefixLength uint8
}

// FWPM_DISPLAY_DATA0 mirrors Win32 fwpmtypes.h FWPM_DISPLAY_DATA0 on amd64 (16 bytes).
type FWPM_DISPLAY_DATA0 struct {
	Name        *uint16
	Description *uint16
}

// FWP_VALUE0 mirrors Win32 fwptypes.h FWP_VALUE0 on amd64 (16 bytes).
type FWP_VALUE0 struct {
	Type  uint32
	_     [4]byte
	Value uint64
}

// FWP_CONDITION_VALUE0 mirrors Win32 fwptypes.h FWP_CONDITION_VALUE0 on amd64 (16 bytes).
type FWP_CONDITION_VALUE0 struct {
	Type  uint32
	_     [4]byte
	Value uint64
}

// FWPM_FILTER_CONDITION0 mirrors Win32 fwpmtypes.h FWPM_FILTER_CONDITION0 on amd64 (40 bytes).
type FWPM_FILTER_CONDITION0 struct {
	FieldKey       windows.GUID
	MatchType      uint32
	_              [4]byte
	ConditionValue FWP_CONDITION_VALUE0
}

// FWPM_ACTION0 mirrors Win32 fwpmtypes.h FWPM_ACTION0 on amd64 (20 bytes, 4-byte aligned).
type FWPM_ACTION0 struct {
	Type       uint32
	FilterType windows.GUID
}

// FWPM_SESSION0 mirrors Win32 fwpmtypes.h FWPM_SESSION0 on amd64 (72 bytes).
type FWPM_SESSION0 struct {
	SessionKey           windows.GUID
	DisplayData          FWPM_DISPLAY_DATA0
	Flags                uint32
	TxnWaitTimeoutInMSec uint32
	ProcessID            uint32
	_                    [4]byte
	SID                  *windows.SID
	Username             *uint16
	KernelMode           int32
	_                    [4]byte
}

// FWPM_SUBLAYER0 mirrors Win32 fwpmtypes.h FWPM_SUBLAYER0 on amd64 (72 bytes).
type FWPM_SUBLAYER0 struct {
	SubLayerKey  windows.GUID
	DisplayData  FWPM_DISPLAY_DATA0
	Flags        uint32
	_            [4]byte
	ProviderKey  *windows.GUID
	ProviderData FWP_BYTE_BLOB
	Weight       uint16
	_            [6]byte
}

// FWPM_FILTER0 mirrors Win32 fwpmtypes.h FWPM_FILTER0 on amd64 (200 bytes).
type FWPM_FILTER0 struct {
	FilterKey           windows.GUID
	DisplayData         FWPM_DISPLAY_DATA0
	Flags               uint32
	_                   [4]byte
	ProviderKey         *windows.GUID
	ProviderData        FWP_BYTE_BLOB
	LayerKey            windows.GUID
	SubLayerKey         windows.GUID
	Weight              FWP_VALUE0
	NumFilterConditions uint32
	_                   [4]byte
	FilterCondition     *FWPM_FILTER_CONDITION0
	Action              FWPM_ACTION0
	_                   [4]byte // align union { UINT64 rawContext; GUID providerContextKey; } to 8 bytes
	RawContext          uint64
	_                   [8]byte // remainder of 16-byte providerContextKey union member
	Reserved            *windows.GUID
	FilterID            uint64
	EffectiveWeight     FWP_VALUE0
}

// Gate controls the Stage 2 dynamic WFP non-loopback network block and active TCP teardown.
type Gate interface {
	Engage(exePath string, pids []uint32) (killedTCP int, err error)
	RebindPIDs(exePath string, pids []uint32) (killedTCP int, err error)
	Disengage() error
	Active() bool
}

type wfpBackend interface {
	engineOpen(session *FWPM_SESSION0) (windows.Handle, error)
	engineClose(handle windows.Handle) error
	txBegin(handle windows.Handle) error
	txCommit(handle windows.Handle) error
	txAbort(handle windows.Handle) error
	subLayerAdd(handle windows.Handle, subLayer *FWPM_SUBLAYER0) error
	filterAdd(handle windows.Handle, filter *FWPM_FILTER0) (uint64, error)
	getAppIDFromFileName(exePath string) (*FWP_BYTE_BLOB, error)
	freeMemory(p unsafe.Pointer)
}

type tcpBackend interface {
	listNonLoopbackTCP4(pid uint32) ([]procnet.TCPEntry, error)
	deleteTCPConnection(entry procnet.TCPEntry) error
}

// DynamicGate manages a dynamic BFE session (FWPM_SESSION_FLAG_DYNAMIC) that permits
// loopback IPC while blocking non-loopback outbound connections for a target executable.
type DynamicGate struct {
	mu      sync.Mutex
	wfp     wfpBackend
	tcp     tcpBackend
	sleep   func(time.Duration)
	active  bool
	handle  windows.Handle
	exePath string
}

// NewDynamicGate constructs a production Gate backed by fwpuclnt.dll and iphlpapi.dll.
func NewDynamicGate() Gate {
	return newDynamicGateWithDeps(realWFPBackend{}, realTCPBackend{}, time.Sleep)
}

func newDynamicGateWithDeps(wfp wfpBackend, tcp tcpBackend, sleep func(time.Duration)) *DynamicGate {
	if sleep == nil {
		sleep = time.Sleep
	}
	return &DynamicGate{
		wfp:   wfp,
		tcp:   tcp,
		sleep: sleep,
	}
}

// Active reports whether the dynamic WFP session is currently engaged.
func (g *DynamicGate) Active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

// Engage opens a dynamic WFP session, installs loopback permit (weight 10) and AppID block
// (weight 5) rules for exePath on V4/V6 ALE_AUTH_CONNECT layers, and sweeps active non-loopback
// IPv4 TCP connections for pids at 0ms, 200ms, and 500ms. Calling Engage repeatedly with the
// same normalized exePath is an idempotent no-op.
func (g *DynamicGate) Engage(exePath string, pids []uint32) (int, error) {
	normExe, err := normalizeExePath(exePath)
	if err != nil {
		return 0, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.active {
		if strings.EqualFold(g.exePath, normExe) {
			return 0, nil
		}
		if err := g.disengageLocked(); err != nil {
			return 0, fmt.Errorf("replace active WFP gate: %w", err)
		}
	}

	if err := g.engageFiltersLocked(normExe); err != nil {
		return 0, err
	}

	return g.sweepTCP(pids)
}

// RebindPIDs ensures the WFP gate matches exePath (replacing filters cleanly if exePath changed)
// and sweeps non-loopback IPv4 TCP connections for the updated PID set at 0ms, 200ms, and 500ms.
func (g *DynamicGate) RebindPIDs(exePath string, pids []uint32) (int, error) {
	normExe, err := normalizeExePath(exePath)
	if err != nil {
		return 0, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.active {
		if err := g.engageFiltersLocked(normExe); err != nil {
			return 0, err
		}
	} else if !strings.EqualFold(g.exePath, normExe) {
		if err := g.disengageLocked(); err != nil {
			return 0, fmt.Errorf("close previous WFP session: %w", err)
		}
		if err := g.engageFiltersLocked(normExe); err != nil {
			return 0, err
		}
	}

	return g.sweepTCP(pids)
}

// Disengage closes the dynamic WFP session handle so the kernel BFE immediately removes
// the registered sublayer and filters.
func (g *DynamicGate) Disengage() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.disengageLocked()
}

func (g *DynamicGate) disengageLocked() error {
	if !g.active {
		return nil
	}
	handle := g.handle
	g.active = false
	g.handle = 0
	g.exePath = ""
	if handle != 0 {
		return g.wfp.engineClose(handle)
	}
	return nil
}

type dynamicFilterPlan struct {
	subLayerKey windows.GUID
	v4Loopback  FWP_V4_ADDR_AND_MASK
	v6Loopback  FWP_V6_ADDR_AND_MASK
	v4Conds     [2]FWPM_FILTER_CONDITION0
	v6Conds     [2]FWPM_FILTER_CONDITION0
	appConds    [1]FWPM_FILTER_CONDITION0
}

func buildDynamicFilterPlan(subLayerKey windows.GUID, appID *FWP_BYTE_BLOB) *dynamicFilterPlan {
	plan := &dynamicFilterPlan{
		subLayerKey: subLayerKey,
		v4Loopback: FWP_V4_ADDR_AND_MASK{
			Addr: 0x7F000000, // 127.0.0.0 in host byte order
			Mask: 0xFF000000, // 255.0.0.0 in host byte order
		},
		v6Loopback: FWP_V6_ADDR_AND_MASK{
			Addr:         [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1},
			PrefixLength: 128,
		},
	}

	plan.v4Conds = [2]FWPM_FILTER_CONDITION0{
		{
			FieldKey:  FWPM_CONDITION_FLAGS,
			MatchType: FWP_MATCH_FLAGS_ALL_SET,
			ConditionValue: FWP_CONDITION_VALUE0{
				Type:  FWP_UINT32,
				Value: uint64(FWP_CONDITION_FLAG_IS_LOOPBACK),
			},
		},
		{
			FieldKey:  FWPM_CONDITION_IP_REMOTE_ADDRESS,
			MatchType: FWP_MATCH_EQUAL,
			ConditionValue: FWP_CONDITION_VALUE0{
				Type:  FWP_V4_ADDR_MASK,
				Value: uint64(uintptr(unsafe.Pointer(&plan.v4Loopback))),
			},
		},
	}

	plan.v6Conds = [2]FWPM_FILTER_CONDITION0{
		{
			FieldKey:  FWPM_CONDITION_FLAGS,
			MatchType: FWP_MATCH_FLAGS_ALL_SET,
			ConditionValue: FWP_CONDITION_VALUE0{
				Type:  FWP_UINT32,
				Value: uint64(FWP_CONDITION_FLAG_IS_LOOPBACK),
			},
		},
		{
			FieldKey:  FWPM_CONDITION_IP_REMOTE_ADDRESS,
			MatchType: FWP_MATCH_EQUAL,
			ConditionValue: FWP_CONDITION_VALUE0{
				Type:  FWP_V6_ADDR_MASK,
				Value: uint64(uintptr(unsafe.Pointer(&plan.v6Loopback))),
			},
		},
	}

	plan.appConds = [1]FWPM_FILTER_CONDITION0{
		{
			FieldKey:  FWPM_CONDITION_ALE_APP_ID,
			MatchType: FWP_MATCH_EQUAL,
			ConditionValue: FWP_CONDITION_VALUE0{
				Type:  FWP_BYTE_BLOB_TYPE,
				Value: uint64(uintptr(unsafe.Pointer(appID))),
			},
		},
	}

	return plan
}

func (g *DynamicGate) engageFiltersLocked(normExe string) error {
	sessionName, err := windows.UTF16PtrFromString("AntigravityWatchdog Dynamic Gate")
	if err != nil {
		return err
	}
	sessionDesc, err := windows.UTF16PtrFromString("Dynamic non-loopback network gate")
	if err != nil {
		return err
	}
	session := FWPM_SESSION0{
		SessionKey: newRandomGUID(),
		DisplayData: FWPM_DISPLAY_DATA0{
			Name:        sessionName,
			Description: sessionDesc,
		},
		Flags: FWPM_SESSION_FLAG_DYNAMIC,
	}

	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(sessionName)
	pinner.Pin(sessionDesc)
	pinner.Pin(&session)

	handle, err := g.wfp.engineOpen(&session)
	if err != nil {
		return fmt.Errorf("FwpmEngineOpen0: %w", err)
	}

	closeOnErr := true
	defer func() {
		if closeOnErr && handle != 0 {
			_ = g.wfp.engineClose(handle)
		}
	}()

	appID, err := g.wfp.getAppIDFromFileName(normExe)
	if err != nil {
		return fmt.Errorf("resolve AppID for %q: %w", normExe, err)
	}
	defer func() {
		g.wfp.freeMemory(unsafe.Pointer(&appID))
	}()

	if err := g.wfp.txBegin(handle); err != nil {
		return fmt.Errorf("FwpmTransactionBegin0: %w", err)
	}

	committed := false
	defer func() {
		if !committed {
			_ = g.wfp.txAbort(handle)
		}
	}()

	subLayerKey := newRandomGUID()
	subLayerName, err := windows.UTF16PtrFromString("AntigravityWatchdog Dynamic Sublayer")
	if err != nil {
		return err
	}
	subLayerDesc, err := windows.UTF16PtrFromString("Isolates AntigravityWatchdog loopback permit and AppID block rules")
	if err != nil {
		return err
	}
	pinner.Pin(subLayerName)
	pinner.Pin(subLayerDesc)

	subLayer := FWPM_SUBLAYER0{
		SubLayerKey: subLayerKey,
		DisplayData: FWPM_DISPLAY_DATA0{
			Name:        subLayerName,
			Description: subLayerDesc,
		},
		Flags:  FWPM_SUBLAYER_FLAG_NONE,
		Weight: wfpSublayerWeight,
	}
	pinner.Pin(&subLayer)
	if err := g.wfp.subLayerAdd(handle, &subLayer); err != nil {
		return fmt.Errorf("FwpmSubLayerAdd0: %w", err)
	}

	plan := buildDynamicFilterPlan(subLayerKey, appID)
	pinner.Pin(plan)

	filters := []struct {
		name   string
		desc   string
		layer  windows.GUID
		weight uint64
		action uint32
		conds  []FWPM_FILTER_CONDITION0
	}{
		{
			name:   "AntigravityWatchdog Permit Loopback V4",
			desc:   "Allow IPv4 loopback traffic while gate is engaged",
			layer:  FWPM_LAYER_ALE_AUTH_CONNECT_V4,
			weight: wfpFilterWeightLoopbackAllow,
			action: FWP_ACTION_PERMIT,
			conds:  plan.v4Conds[:],
		},
		{
			name:   "AntigravityWatchdog Permit Loopback V6",
			desc:   "Allow IPv6 loopback traffic while gate is engaged",
			layer:  FWPM_LAYER_ALE_AUTH_CONNECT_V6,
			weight: wfpFilterWeightLoopbackAllow,
			action: FWP_ACTION_PERMIT,
			conds:  plan.v6Conds[:],
		},
		{
			name:   "AntigravityWatchdog Block App Non-Loopback V4",
			desc:   "Block IPv4 outbound connections for target executable",
			layer:  FWPM_LAYER_ALE_AUTH_CONNECT_V4,
			weight: wfpFilterWeightAppBlock,
			action: FWP_ACTION_BLOCK,
			conds:  plan.appConds[:],
		},
		{
			name:   "AntigravityWatchdog Block App Non-Loopback V6",
			desc:   "Block IPv6 outbound connections for target executable",
			layer:  FWPM_LAYER_ALE_AUTH_CONNECT_V6,
			weight: wfpFilterWeightAppBlock,
			action: FWP_ACTION_BLOCK,
			conds:  plan.appConds[:],
		},
	}

	for _, spec := range filters {
		filterName, err := windows.UTF16PtrFromString(spec.name)
		if err != nil {
			return err
		}
		filterDesc, err := windows.UTF16PtrFromString(spec.desc)
		if err != nil {
			return err
		}
		pinner.Pin(filterName)
		pinner.Pin(filterDesc)

		f := FWPM_FILTER0{
			FilterKey: newRandomGUID(),
			DisplayData: FWPM_DISPLAY_DATA0{
				Name:        filterName,
				Description: filterDesc,
			},
			Flags:       FWP_FILTER_FLAG_NONE,
			LayerKey:    spec.layer,
			SubLayerKey: subLayerKey,
			Weight: FWP_VALUE0{
				Type:  FWP_UINT8,
				Value: spec.weight,
			},
			NumFilterConditions: uint32(len(spec.conds)),
			FilterCondition:     &spec.conds[0],
			Action: FWPM_ACTION0{
				Type: spec.action,
			},
		}
		pinner.Pin(&f)
		if _, err := g.wfp.filterAdd(handle, &f); err != nil {
			return fmt.Errorf("FwpmFilterAdd0(%s): %w", spec.name, err)
		}
	}

	if err := g.wfp.txCommit(handle); err != nil {
		return fmt.Errorf("FwpmTransactionCommit0: %w", err)
	}

	committed = true
	closeOnErr = false
	g.handle = handle
	g.exePath = normExe
	g.active = true
	runtime.KeepAlive(appID)
	return nil
}

// sweepTCP runs 3 SetTcpEntry sweeps at 0ms, 200ms, and 500ms across all valid non-zero PIDs.
func (g *DynamicGate) sweepTCP(pids []uint32) (int, error) {
	validPIDs := uniqueNonZeroPIDs(pids)
	if len(validPIDs) == 0 {
		return 0, nil
	}

	delays := []time.Duration{0, 200 * time.Millisecond, 300 * time.Millisecond}
	totalKilled := 0
	var errs []error

	for _, d := range delays {
		if d > 0 {
			g.sleep(d)
		}
		for _, pid := range validPIDs {
			entries, err := g.tcp.listNonLoopbackTCP4(pid)
			if err != nil {
				errs = append(errs, fmt.Errorf("list TCP for PID %d: %w", pid, err))
				continue
			}
			for _, entry := range entries {
				if !isKillableTCPState(entry.State) {
					continue
				}
				if err := g.tcp.deleteTCPConnection(entry); err == nil {
					totalKilled++
				}
			}
		}
	}

	return totalKilled, errors.Join(errs...)
}

func isKillableTCPState(state uint32) bool {
	return state == procnet.TCPStateEstab ||
		state == procnet.TCPStateSynSent ||
		state == procnet.TCPStateSynRcvd
}

func uniqueNonZeroPIDs(pids []uint32) []uint32 {
	if len(pids) == 0 {
		return nil
	}
	seen := make(map[uint32]struct{}, len(pids))
	out := make([]uint32, 0, len(pids))
	for _, pid := range pids {
		if pid == 0 {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		out = append(out, pid)
	}
	return out
}

func normalizeExePath(exePath string) (string, error) {
	trimmed := strings.TrimSpace(exePath)
	if trimmed == "" {
		return "", errors.New("executable path must not be empty")
	}
	return filepath.Clean(trimmed), nil
}

func newRandomGUID() windows.GUID {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0F) | 0x40
	b[8] = (b[8] & 0x3F) | 0x80
	return windows.GUID{
		Data1: binary.LittleEndian.Uint32(b[0:4]),
		Data2: binary.LittleEndian.Uint16(b[4:6]),
		Data3: binary.LittleEndian.Uint16(b[6:8]),
		Data4: [8]byte(b[8:16]),
	}
}

type realWFPBackend struct{}

func (realWFPBackend) engineOpen(session *FWPM_SESSION0) (windows.Handle, error) {
	var handle windows.Handle
	r1, _, _ := procFwpmEngineOpen0.Call(
		0,
		uintptr(RPC_C_AUTHN_WINNT),
		0,
		uintptr(unsafe.Pointer(session)),
		uintptr(unsafe.Pointer(&handle)),
	)
	if r1 != 0 {
		return 0, windows.Errno(r1)
	}
	return handle, nil
}

func (realWFPBackend) engineClose(handle windows.Handle) error {
	r1, _, _ := procFwpmEngineClose0.Call(uintptr(handle))
	if r1 != 0 {
		return windows.Errno(r1)
	}
	return nil
}

func (realWFPBackend) txBegin(handle windows.Handle) error {
	r1, _, _ := procFwpmTransactionBegin0.Call(uintptr(handle), 0)
	if r1 != 0 {
		return windows.Errno(r1)
	}
	return nil
}

func (realWFPBackend) txCommit(handle windows.Handle) error {
	r1, _, _ := procFwpmTransactionCommit0.Call(uintptr(handle))
	if r1 != 0 {
		return windows.Errno(r1)
	}
	return nil
}

func (realWFPBackend) txAbort(handle windows.Handle) error {
	r1, _, _ := procFwpmTransactionAbort0.Call(uintptr(handle))
	if r1 != 0 {
		return windows.Errno(r1)
	}
	return nil
}

func (realWFPBackend) subLayerAdd(handle windows.Handle, subLayer *FWPM_SUBLAYER0) error {
	r1, _, _ := procFwpmSubLayerAdd0.Call(uintptr(handle), uintptr(unsafe.Pointer(subLayer)), 0)
	if r1 != 0 {
		return windows.Errno(r1)
	}
	return nil
}

func (realWFPBackend) filterAdd(handle windows.Handle, filter *FWPM_FILTER0) (uint64, error) {
	var filterID uint64
	r1, _, _ := procFwpmFilterAdd0.Call(
		uintptr(handle),
		uintptr(unsafe.Pointer(filter)),
		0,
		uintptr(unsafe.Pointer(&filterID)),
	)
	if r1 != 0 {
		return 0, windows.Errno(r1)
	}
	return filterID, nil
}

func (b realWFPBackend) getAppIDFromFileName(exePath string) (*FWP_BYTE_BLOB, error) {
	nameUTF16, err := windows.UTF16PtrFromString(exePath)
	if err != nil {
		return nil, err
	}
	var appID *FWP_BYTE_BLOB
	r1, _, _ := procFwpmGetAppIdFromFileName.Call(
		uintptr(unsafe.Pointer(nameUTF16)),
		uintptr(unsafe.Pointer(&appID)),
	)
	runtime.KeepAlive(nameUTF16)
	if r1 != 0 {
		return nil, windows.Errno(r1)
	}
	if appID == nil || appID.Size == 0 || appID.Data == nil {
		if appID != nil {
			b.freeMemory(unsafe.Pointer(&appID))
		}
		return nil, errors.New("FwpmGetAppIdFromFileName0 returned empty AppID blob")
	}
	return appID, nil
}

func (realWFPBackend) freeMemory(p unsafe.Pointer) {
	_, _, _ = procFwpmFreeMemory0.Call(uintptr(p))
}

type realTCPBackend struct{}

func (realTCPBackend) listNonLoopbackTCP4(pid uint32) ([]procnet.TCPEntry, error) {
	return procnet.ListNonLoopbackTCP4(pid)
}

func (realTCPBackend) deleteTCPConnection(entry procnet.TCPEntry) error {
	return procnet.DeleteTCPConnection(entry)
}
