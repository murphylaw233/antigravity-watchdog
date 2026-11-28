//go:build windows

package wfp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/murphylaw233/antigravity-watchdog/internal/procnet"
	"golang.org/x/sys/windows"
)

func TestWFPStructSizesAndAlignments(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Fatalf("expected 64-bit amd64 pointer size, got %d", unsafe.Sizeof(uintptr(0)))
	}

	assertLayout := func(name string, gotSize, wantSize uintptr, offsets [][2]uintptr, fieldNames []string) {
		t.Helper()
		if gotSize != wantSize {
			t.Errorf("%s size = %d, want %d", name, gotSize, wantSize)
		}
		for i, pair := range offsets {
			if pair[0] != pair[1] {
				t.Errorf("%s.%s offset = %d, want %d", name, fieldNames[i], pair[0], pair[1])
			}
		}
	}

	var blob FWP_BYTE_BLOB
	assertLayout("FWP_BYTE_BLOB", unsafe.Sizeof(blob), 16, [][2]uintptr{
		{unsafe.Offsetof(blob.Size), 0},
		{unsafe.Offsetof(blob.Data), 8},
	}, []string{"Size", "Data"})

	var v4 FWP_V4_ADDR_AND_MASK
	assertLayout("FWP_V4_ADDR_AND_MASK", unsafe.Sizeof(v4), 8, [][2]uintptr{
		{unsafe.Offsetof(v4.Addr), 0},
		{unsafe.Offsetof(v4.Mask), 4},
	}, []string{"Addr", "Mask"})

	var v6 FWP_V6_ADDR_AND_MASK
	assertLayout("FWP_V6_ADDR_AND_MASK", unsafe.Sizeof(v6), 17, [][2]uintptr{
		{unsafe.Offsetof(v6.Addr), 0},
		{unsafe.Offsetof(v6.PrefixLength), 16},
	}, []string{"Addr", "PrefixLength"})

	var disp FWPM_DISPLAY_DATA0
	assertLayout("FWPM_DISPLAY_DATA0", unsafe.Sizeof(disp), 16, [][2]uintptr{
		{unsafe.Offsetof(disp.Name), 0},
		{unsafe.Offsetof(disp.Description), 8},
	}, []string{"Name", "Description"})

	var val FWP_VALUE0
	assertLayout("FWP_VALUE0", unsafe.Sizeof(val), 16, [][2]uintptr{
		{unsafe.Offsetof(val.Type), 0},
		{unsafe.Offsetof(val.Value), 8},
	}, []string{"Type", "Value"})

	var cval FWP_CONDITION_VALUE0
	assertLayout("FWP_CONDITION_VALUE0", unsafe.Sizeof(cval), 16, [][2]uintptr{
		{unsafe.Offsetof(cval.Type), 0},
		{unsafe.Offsetof(cval.Value), 8},
	}, []string{"Type", "Value"})

	var cond FWPM_FILTER_CONDITION0
	assertLayout("FWPM_FILTER_CONDITION0", unsafe.Sizeof(cond), 40, [][2]uintptr{
		{unsafe.Offsetof(cond.FieldKey), 0},
		{unsafe.Offsetof(cond.MatchType), 16},
		{unsafe.Offsetof(cond.ConditionValue), 24},
	}, []string{"FieldKey", "MatchType", "ConditionValue"})

	var act FWPM_ACTION0
	assertLayout("FWPM_ACTION0", unsafe.Sizeof(act), 20, [][2]uintptr{
		{unsafe.Offsetof(act.Type), 0},
		{unsafe.Offsetof(act.FilterType), 4},
	}, []string{"Type", "FilterType"})

	var sess FWPM_SESSION0
	assertLayout("FWPM_SESSION0", unsafe.Sizeof(sess), 72, [][2]uintptr{
		{unsafe.Offsetof(sess.SessionKey), 0},
		{unsafe.Offsetof(sess.DisplayData), 16},
		{unsafe.Offsetof(sess.Flags), 32},
		{unsafe.Offsetof(sess.TxnWaitTimeoutInMSec), 36},
		{unsafe.Offsetof(sess.ProcessID), 40},
		{unsafe.Offsetof(sess.SID), 48},
		{unsafe.Offsetof(sess.Username), 56},
		{unsafe.Offsetof(sess.KernelMode), 64},
	}, []string{"SessionKey", "DisplayData", "Flags", "TxnWaitTimeoutInMSec", "ProcessID", "SID", "Username", "KernelMode"})

	var sub FWPM_SUBLAYER0
	assertLayout("FWPM_SUBLAYER0", unsafe.Sizeof(sub), 72, [][2]uintptr{
		{unsafe.Offsetof(sub.SubLayerKey), 0},
		{unsafe.Offsetof(sub.DisplayData), 16},
		{unsafe.Offsetof(sub.Flags), 32},
		{unsafe.Offsetof(sub.ProviderKey), 40},
		{unsafe.Offsetof(sub.ProviderData), 48},
		{unsafe.Offsetof(sub.Weight), 64},
	}, []string{"SubLayerKey", "DisplayData", "Flags", "ProviderKey", "ProviderData", "Weight"})

	var flt FWPM_FILTER0
	assertLayout("FWPM_FILTER0", unsafe.Sizeof(flt), 200, [][2]uintptr{
		{unsafe.Offsetof(flt.FilterKey), 0},
		{unsafe.Offsetof(flt.DisplayData), 16},
		{unsafe.Offsetof(flt.Flags), 32},
		{unsafe.Offsetof(flt.ProviderKey), 40},
		{unsafe.Offsetof(flt.ProviderData), 48},
		{unsafe.Offsetof(flt.LayerKey), 64},
		{unsafe.Offsetof(flt.SubLayerKey), 80},
		{unsafe.Offsetof(flt.Weight), 96},
		{unsafe.Offsetof(flt.NumFilterConditions), 112},
		{unsafe.Offsetof(flt.FilterCondition), 120},
		{unsafe.Offsetof(flt.Action), 128},
		{unsafe.Offsetof(flt.RawContext), 152},
		{unsafe.Offsetof(flt.Reserved), 168},
		{unsafe.Offsetof(flt.FilterID), 176},
		{unsafe.Offsetof(flt.EffectiveWeight), 184},
	}, []string{
		"FilterKey", "DisplayData", "Flags", "ProviderKey", "ProviderData",
		"LayerKey", "SubLayerKey", "Weight", "NumFilterConditions", "FilterCondition",
		"Action", "RawContext", "Reserved", "FilterID", "EffectiveWeight",
	})

	// Verify critical Win32 constants and GUID values.
	if FWPM_SESSION_FLAG_DYNAMIC != 0x00000001 {
		t.Errorf("FWPM_SESSION_FLAG_DYNAMIC = 0x%x, want 0x1", FWPM_SESSION_FLAG_DYNAMIC)
	}
	if FWP_CONDITION_FLAG_IS_LOOPBACK != 0x00000001 {
		t.Errorf("FWP_CONDITION_FLAG_IS_LOOPBACK = 0x%x, want 0x1", FWP_CONDITION_FLAG_IS_LOOPBACK)
	}
	if FWP_MATCH_EQUAL != 0 || FWP_MATCH_FLAGS_ALL_SET != 6 {
		t.Errorf("match enum mismatch: EQUAL=%d FLAGS_ALL_SET=%d", FWP_MATCH_EQUAL, FWP_MATCH_FLAGS_ALL_SET)
	}
	if FWP_EMPTY != 0 || FWP_UINT8 != 1 || FWP_UINT32 != 3 || FWP_BYTE_BLOB_TYPE != 12 || FWP_V4_ADDR_MASK != 0x100 || FWP_V6_ADDR_MASK != 0x101 {
		t.Errorf("data type enum mismatch: EMPTY=%d UINT8=%d UINT32=%d BLOB=%d V4=%d V6=%d",
			FWP_EMPTY, FWP_UINT8, FWP_UINT32, FWP_BYTE_BLOB_TYPE, FWP_V4_ADDR_MASK, FWP_V6_ADDR_MASK)
	}
	if FWP_ACTION_BLOCK != 0x00001001 || FWP_ACTION_PERMIT != 0x00001002 {
		t.Errorf("action enum mismatch: BLOCK=0x%x PERMIT=0x%x", FWP_ACTION_BLOCK, FWP_ACTION_PERMIT)
	}
	if FWP_FILTER_FLAG_NONE != 0 {
		t.Errorf("FWP_FILTER_FLAG_NONE = 0x%x, want 0", FWP_FILTER_FLAG_NONE)
	}

	guidChecks := []struct {
		name string
		got  windows.GUID
		want string
	}{
		{"FWPM_LAYER_ALE_AUTH_CONNECT_V4", FWPM_LAYER_ALE_AUTH_CONNECT_V4, "{c38d57d1-05a7-4c33-904f-7fbceee60e82}"},
		{"FWPM_LAYER_ALE_AUTH_CONNECT_V6", FWPM_LAYER_ALE_AUTH_CONNECT_V6, "{4a72393b-319f-44bc-84c3-ba54dcb3b6b4}"},
		{"FWPM_CONDITION_ALE_APP_ID", FWPM_CONDITION_ALE_APP_ID, "{d78e1e87-8644-4ea5-9437-d809ecefc971}"},
		{"FWPM_CONDITION_FLAGS", FWPM_CONDITION_FLAGS, "{632ce23b-5167-435c-86d7-e903684aa80c}"},
		{"FWPM_CONDITION_IP_REMOTE_ADDRESS", FWPM_CONDITION_IP_REMOTE_ADDRESS, "{b235ae9a-1d64-49b8-a44c-5ff3d9095045}"},
	}
	for _, gc := range guidChecks {
		if !strings.EqualFold(gc.got.String(), gc.want) {
			t.Errorf("%s = %s, want %s", gc.name, gc.got.String(), gc.want)
		}
	}
}

func TestDynamicFilterPlanConditions(t *testing.T) {
	subKey := newRandomGUID()
	rawAppID := []byte(`\device\harddiskvolume3\apps\language_server.exe`)
	blob := &FWP_BYTE_BLOB{
		Size: uint32(len(rawAppID)),
		Data: &rawAppID[0],
	}

	plan := buildDynamicFilterPlan(subKey, blob)
	if plan.v4Loopback.Addr != 0x7F000000 || plan.v4Loopback.Mask != 0xFF000000 {
		t.Fatalf("v4Loopback = %+v, want 127.0.0.0/8 in host byte order", plan.v4Loopback)
	}
	wantV6 := [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	if plan.v6Loopback.Addr != wantV6 || plan.v6Loopback.PrefixLength != 128 {
		t.Fatalf("v6Loopback = %+v, want ::1/128", plan.v6Loopback)
	}

	if plan.v4Conds[0].FieldKey != FWPM_CONDITION_FLAGS ||
		plan.v4Conds[0].MatchType != FWP_MATCH_FLAGS_ALL_SET ||
		plan.v4Conds[0].ConditionValue.Type != FWP_UINT32 ||
		plan.v4Conds[0].ConditionValue.Value != uint64(FWP_CONDITION_FLAG_IS_LOOPBACK) {
		t.Fatalf("unexpected v4Conds[0]: %+v", plan.v4Conds[0])
	}
	if plan.v4Conds[1].FieldKey != FWPM_CONDITION_IP_REMOTE_ADDRESS ||
		plan.v4Conds[1].MatchType != FWP_MATCH_EQUAL ||
		plan.v4Conds[1].ConditionValue.Type != FWP_V4_ADDR_MASK ||
		plan.v4Conds[1].ConditionValue.Value != uint64(uintptr(unsafe.Pointer(&plan.v4Loopback))) {
		t.Fatalf("unexpected v4Conds[1]: %+v", plan.v4Conds[1])
	}

	if plan.v6Conds[1].FieldKey != FWPM_CONDITION_IP_REMOTE_ADDRESS ||
		plan.v6Conds[1].MatchType != FWP_MATCH_EQUAL ||
		plan.v6Conds[1].ConditionValue.Type != FWP_V6_ADDR_MASK ||
		plan.v6Conds[1].ConditionValue.Value != uint64(uintptr(unsafe.Pointer(&plan.v6Loopback))) {
		t.Fatalf("unexpected v6Conds[1]: %+v", plan.v6Conds[1])
	}

	if plan.appConds[0].FieldKey != FWPM_CONDITION_ALE_APP_ID ||
		plan.appConds[0].MatchType != FWP_MATCH_EQUAL ||
		plan.appConds[0].ConditionValue.Type != FWP_BYTE_BLOB_TYPE ||
		plan.appConds[0].ConditionValue.Value != uint64(uintptr(unsafe.Pointer(blob))) {
		t.Fatalf("unexpected appConds[0]: %+v", plan.appConds[0])
	}
}

type recordedCondition struct {
	fieldKey  windows.GUID
	matchType uint32
	valType   uint32
	valScalar uint64
	blobExe   string
}

type recordedFilter struct {
	layerKey    windows.GUID
	subLayerKey windows.GUID
	flags       uint32
	weightType  uint32
	weightVal   uint64
	actionType  uint32
	conditions  []recordedCondition
}

type mockWFPBackend struct {
	nextHandle    windows.Handle
	openCount     int
	closeCount    int
	closedHandles []windows.Handle
	txBegins      int
	txCommits     int
	txAborts      int
	subLayers     []FWPM_SUBLAYER0
	filters       []recordedFilter
	appIDCalls    []string
	appIDByAddr   map[uint64]string
	freeCalls     int
	liveBlobs     int
	failAddAt     int // 1-based filterAdd call to fail; 0 = never
}

func (m *mockWFPBackend) engineOpen(session *FWPM_SESSION0) (windows.Handle, error) {
	m.openCount++
	if session == nil || session.Flags != FWPM_SESSION_FLAG_DYNAMIC {
		return 0, errors.New("expected FWPM_SESSION_FLAG_DYNAMIC")
	}
	m.nextHandle++
	return m.nextHandle, nil
}

func (m *mockWFPBackend) engineClose(handle windows.Handle) error {
	m.closeCount++
	m.closedHandles = append(m.closedHandles, handle)
	return nil
}

func (m *mockWFPBackend) txBegin(handle windows.Handle) error {
	m.txBegins++
	return nil
}

func (m *mockWFPBackend) txCommit(handle windows.Handle) error {
	m.txCommits++
	return nil
}

func (m *mockWFPBackend) txAbort(handle windows.Handle) error {
	m.txAborts++
	return nil
}

func (m *mockWFPBackend) subLayerAdd(handle windows.Handle, subLayer *FWPM_SUBLAYER0) error {
	m.subLayers = append(m.subLayers, *subLayer)
	return nil
}

func (m *mockWFPBackend) filterAdd(handle windows.Handle, filter *FWPM_FILTER0) (uint64, error) {
	if m.failAddAt > 0 && len(m.filters)+1 == m.failAddAt {
		return 0, errors.New("injected filterAdd failure")
	}

	rf := recordedFilter{
		layerKey:    filter.LayerKey,
		subLayerKey: filter.SubLayerKey,
		flags:       filter.Flags,
		weightType:  filter.Weight.Type,
		weightVal:   filter.Weight.Value,
		actionType:  filter.Action.Type,
	}
	if filter.NumFilterConditions > 0 && filter.FilterCondition != nil {
		rawConds := unsafe.Slice(filter.FilterCondition, filter.NumFilterConditions)
		for _, c := range rawConds {
			rc := recordedCondition{
				fieldKey:  c.FieldKey,
				matchType: c.MatchType,
				valType:   c.ConditionValue.Type,
				valScalar: c.ConditionValue.Value,
			}
			if c.ConditionValue.Type == FWP_BYTE_BLOB_TYPE {
				rc.blobExe = m.appIDByAddr[c.ConditionValue.Value]
			}
			rf.conditions = append(rf.conditions, rc)
		}
	}
	m.filters = append(m.filters, rf)
	return uint64(len(m.filters)), nil
}

func (m *mockWFPBackend) getAppIDFromFileName(exePath string) (*FWP_BYTE_BLOB, error) {
	m.appIDCalls = append(m.appIDCalls, exePath)
	m.liveBlobs++
	data := []byte(exePath)
	blob := &FWP_BYTE_BLOB{
		Size: uint32(len(data)),
		Data: &data[0],
	}
	if m.appIDByAddr == nil {
		m.appIDByAddr = make(map[uint64]string)
	}
	m.appIDByAddr[uint64(uintptr(unsafe.Pointer(blob)))] = exePath
	return blob, nil
}

func (m *mockWFPBackend) freeMemory(p unsafe.Pointer) {
	m.freeCalls++
	pp := (**FWP_BYTE_BLOB)(p)
	if pp != nil && *pp != nil {
		*pp = nil
		m.liveBlobs--
	}
}

type mockTCPBackend struct {
	listCalls []uint32
	deleted   []procnet.TCPEntry
	rowsByPID map[uint32]func(callIdx int) []procnet.TCPEntry
	callCount map[uint32]int
}

func (m *mockTCPBackend) listNonLoopbackTCP4(pid uint32) ([]procnet.TCPEntry, error) {
	m.listCalls = append(m.listCalls, pid)
	if m.callCount == nil {
		m.callCount = make(map[uint32]int)
	}
	idx := m.callCount[pid]
	m.callCount[pid] = idx + 1
	if fn, ok := m.rowsByPID[pid]; ok {
		return fn(idx), nil
	}
	return nil, nil
}

func (m *mockTCPBackend) deleteTCPConnection(entry procnet.TCPEntry) error {
	m.deleted = append(m.deleted, entry)
	return nil
}

func TestDynamicGateMockedRebindAndIdempotent(t *testing.T) {
	wfpMock := &mockWFPBackend{}
	tcpMock := &mockTCPBackend{
		rowsByPID: map[uint32]func(int) []procnet.TCPEntry{
			1001: func(callIdx int) []procnet.TCPEntry {
				switch callIdx {
				case 0:
					return []procnet.TCPEntry{
						{LocalAddr: 0x6401A8C0, LocalPort: 50001, RemoteAddr: 0x010012C6, RemotePort: 443, State: procnet.TCPStateEstab, OwningPID: 1001},
						{LocalAddr: 0x6401A8C0, LocalPort: 50002, RemoteAddr: 0x010012C6, RemotePort: 443, State: procnet.TCPStateTimeWait, OwningPID: 1001},
					}
				case 1:
					return []procnet.TCPEntry{
						{LocalAddr: 0x6401A8C0, LocalPort: 50003, RemoteAddr: 0x010012C6, RemotePort: 443, State: procnet.TCPStateSynSent, OwningPID: 1001},
					}
				default:
					return nil
				}
			},
			2002: func(callIdx int) []procnet.TCPEntry {
				if callIdx == 2 {
					return []procnet.TCPEntry{
						{LocalAddr: 0x6401A8C0, LocalPort: 51001, RemoteAddr: 0x010012C6, RemotePort: 443, State: procnet.TCPStateSynRcvd, OwningPID: 2002},
					}
				}
				return nil
			},
			3003: func(callIdx int) []procnet.TCPEntry {
				if callIdx == 0 {
					return []procnet.TCPEntry{
						{LocalAddr: 0x6401A8C0, LocalPort: 52001, RemoteAddr: 0x010012C6, RemotePort: 443, State: procnet.TCPStateEstab, OwningPID: 3003},
					}
				}
				return nil
			},
		},
	}

	var sleeps []time.Duration
	gate := newDynamicGateWithDeps(wfpMock, tcpMock, func(d time.Duration) {
		sleeps = append(sleeps, d)
	})

	if gate.Active() {
		t.Fatal("new gate must start inactive")
	}

	exe1 := `C:\Users\alice\AppData\Local\Programs\Antigravity\resources\app\language_server.exe`
	killed, err := gate.Engage(exe1, []uint32{1001})
	if err != nil {
		t.Fatalf("Engage failed: %v", err)
	}
	if !gate.Active() {
		t.Fatal("gate must be active after Engage")
	}
	if killed != 2 {
		t.Fatalf("Engage killedTCP = %d, want 2 (1 Estab at 0ms + 1 SynSent at 200ms)", killed)
	}
	if len(sleeps) != 2 || sleeps[0] != 200*time.Millisecond || sleeps[1] != 300*time.Millisecond {
		t.Fatalf("Engage sweep sleep deltas = %v, want [200ms 300ms] (sweeps at 0ms/200ms/500ms)", sleeps)
	}
	if wfpMock.openCount != 1 || wfpMock.txBegins != 1 || wfpMock.txCommits != 1 || wfpMock.txAborts != 0 {
		t.Fatalf("unexpected WFP tx counts: open=%d begin=%d commit=%d abort=%d",
			wfpMock.openCount, wfpMock.txBegins, wfpMock.txCommits, wfpMock.txAborts)
	}
	if wfpMock.freeCalls != 1 || wfpMock.liveBlobs != 0 {
		t.Fatalf("AppID blob not properly freed: freeCalls=%d liveBlobs=%d", wfpMock.freeCalls, wfpMock.liveBlobs)
	}
	if len(wfpMock.subLayers) != 1 {
		t.Fatalf("sublayer count = %d, want 1", len(wfpMock.subLayers))
	}
	if len(wfpMock.filters) != 4 {
		t.Fatalf("filter count = %d, want 4 (V4/V6 permit + V4/V6 block)", len(wfpMock.filters))
	}

	// Verify sublayer key linkage, weights, actions, and loopback/AppID conditions.
	subKey := wfpMock.subLayers[0].SubLayerKey
	var sawV4Permit, sawV6Permit, sawV4Block, sawV6Block bool
	for _, f := range wfpMock.filters {
		if f.subLayerKey != subKey {
			t.Errorf("filter subLayerKey %v != sublayer %v", f.subLayerKey, subKey)
		}
		if f.weightType != FWP_UINT8 {
			t.Errorf("filter weight type = %d, want FWP_UINT8 (%d)", f.weightType, FWP_UINT8)
		}
		switch {
		case f.layerKey == FWPM_LAYER_ALE_AUTH_CONNECT_V4 && f.actionType == FWP_ACTION_PERMIT:
			sawV4Permit = true
			if f.weightVal != 10 {
				t.Errorf("V4 permit weight = %d, want 10", f.weightVal)
			}
			if len(f.conditions) != 2 {
				t.Errorf("V4 permit conditions = %d, want 2", len(f.conditions))
			} else {
				if f.conditions[0].fieldKey != FWPM_CONDITION_FLAGS || f.conditions[0].matchType != FWP_MATCH_FLAGS_ALL_SET || f.conditions[0].valType != FWP_UINT32 || f.conditions[0].valScalar != uint64(FWP_CONDITION_FLAG_IS_LOOPBACK) {
					t.Errorf("unexpected V4 flags condition: %+v", f.conditions[0])
				}
				if f.conditions[1].fieldKey != FWPM_CONDITION_IP_REMOTE_ADDRESS || f.conditions[1].matchType != FWP_MATCH_EQUAL || f.conditions[1].valType != FWP_V4_ADDR_MASK || f.conditions[1].valScalar == 0 {
					t.Errorf("unexpected V4 remote addr condition: %+v", f.conditions[1])
				}
			}
		case f.layerKey == FWPM_LAYER_ALE_AUTH_CONNECT_V6 && f.actionType == FWP_ACTION_PERMIT:
			sawV6Permit = true
			if f.weightVal != 10 {
				t.Errorf("V6 permit weight = %d, want 10", f.weightVal)
			}
			if len(f.conditions) != 2 {
				t.Errorf("V6 permit conditions = %d, want 2", len(f.conditions))
			} else {
				if f.conditions[0].fieldKey != FWPM_CONDITION_FLAGS || f.conditions[0].matchType != FWP_MATCH_FLAGS_ALL_SET || f.conditions[0].valScalar != uint64(FWP_CONDITION_FLAG_IS_LOOPBACK) {
					t.Errorf("unexpected V6 flags condition: %+v", f.conditions[0])
				}
				if f.conditions[1].fieldKey != FWPM_CONDITION_IP_REMOTE_ADDRESS || f.conditions[1].valType != FWP_V6_ADDR_MASK || f.conditions[1].valScalar == 0 {
					t.Errorf("unexpected V6 remote addr condition: %+v", f.conditions[1])
				}
			}
		case f.layerKey == FWPM_LAYER_ALE_AUTH_CONNECT_V4 && f.actionType == FWP_ACTION_BLOCK:
			sawV4Block = true
			if f.weightVal != 5 {
				t.Errorf("V4 block weight = %d, want 5", f.weightVal)
			}
			if len(f.conditions) != 1 || f.conditions[0].fieldKey != FWPM_CONDITION_ALE_APP_ID || f.conditions[0].valType != FWP_BYTE_BLOB_TYPE || f.conditions[0].blobExe != exe1 {
				t.Errorf("unexpected V4 block condition: %+v", f.conditions)
			}
		case f.layerKey == FWPM_LAYER_ALE_AUTH_CONNECT_V6 && f.actionType == FWP_ACTION_BLOCK:
			sawV6Block = true
			if f.weightVal != 5 {
				t.Errorf("V6 block weight = %d, want 5", f.weightVal)
			}
			if len(f.conditions) != 1 || f.conditions[0].fieldKey != FWPM_CONDITION_ALE_APP_ID || f.conditions[0].valType != FWP_BYTE_BLOB_TYPE || f.conditions[0].blobExe != exe1 {
				t.Errorf("unexpected V6 block condition: %+v", f.conditions)
			}
		}
	}
	if !sawV4Permit || !sawV6Permit || !sawV4Block || !sawV6Block {
		t.Fatalf("missing expected filter set: v4P=%v v6P=%v v4B=%v v6B=%v", sawV4Permit, sawV6Permit, sawV4Block, sawV6Block)
	}

	// Idempotent Engage on equivalent normalized/case path must not recreate WFP session or sleep again.
	sleeps = nil
	uncleanedSameExe := `c:\Users\alice\AppData\Local\Programs\Antigravity\resources\..\resources\app\LANGUAGE_SERVER.EXE`
	killed2, err := gate.Engage(uncleanedSameExe, []uint32{1001})
	if err != nil {
		t.Fatalf("idempotent Engage failed: %v", err)
	}
	if killed2 != 0 || wfpMock.openCount != 1 || len(sleeps) != 0 {
		t.Fatalf("idempotent Engage should be no-op: killed=%d openCount=%d sleeps=%v", killed2, wfpMock.openCount, sleeps)
	}

	// RebindPIDs with same exePath & new PID: keeps WFP session, runs 3 TCP sweeps on new PID 2002.
	sleeps = nil
	killedRebindSameExe, err := gate.RebindPIDs(exe1, []uint32{2002})
	if err != nil {
		t.Fatalf("RebindPIDs same exe failed: %v", err)
	}
	if killedRebindSameExe != 1 {
		t.Fatalf("RebindPIDs(2002) killed = %d, want 1 (SynRcvd at 500ms)", killedRebindSameExe)
	}
	if wfpMock.openCount != 1 || wfpMock.closeCount != 0 {
		t.Fatalf("RebindPIDs same exe must preserve session: open=%d close=%d", wfpMock.openCount, wfpMock.closeCount)
	}
	if len(sleeps) != 2 || sleeps[0] != 200*time.Millisecond || sleeps[1] != 300*time.Millisecond {
		t.Fatalf("RebindPIDs sweep sleep deltas = %v, want [200ms 300ms]", sleeps)
	}

	// RebindPIDs with new exePath & new PID: cleanly replaces WFP session and runs 3 TCP sweeps on PID 3003.
	sleeps = nil
	exe2 := `D:\Apps\Antigravity\v2\language_server_windows_x64.exe`
	killedRebindNewExe, err := gate.RebindPIDs(exe2, []uint32{3003})
	if err != nil {
		t.Fatalf("RebindPIDs new exe failed: %v", err)
	}
	if killedRebindNewExe != 1 {
		t.Fatalf("RebindPIDs(3003) killed = %d, want 1", killedRebindNewExe)
	}
	if wfpMock.closeCount != 1 || wfpMock.openCount != 2 || wfpMock.txCommits != 2 || wfpMock.freeCalls != 2 || wfpMock.liveBlobs != 0 {
		t.Fatalf("RebindPIDs new exe replacement counts wrong: close=%d open=%d commits=%d free=%d live=%d",
			wfpMock.closeCount, wfpMock.openCount, wfpMock.txCommits, wfpMock.freeCalls, wfpMock.liveBlobs)
	}
	if len(sleeps) != 2 || sleeps[0] != 200*time.Millisecond || sleeps[1] != 300*time.Millisecond {
		t.Fatalf("RebindPIDs new exe sweep sleep deltas = %v, want [200ms 300ms]", sleeps)
	}

	// Zero PID safety guard: never call listNonLoopbackTCP4(0).
	if _, err := gate.RebindPIDs(exe2, []uint32{0}); err != nil {
		t.Fatalf("RebindPIDs([0]) failed: %v", err)
	}
	for _, pidArg := range tcpMock.listCalls {
		if pidArg == 0 {
			t.Fatal("listNonLoopbackTCP4(0) was called; unsafe system-wide TCP sweep forbidden")
		}
	}

	// Disengage releases FwpmEngineClose0 and sets Active() == false.
	if err := gate.Disengage(); err != nil {
		t.Fatalf("Disengage failed: %v", err)
	}
	if gate.Active() {
		t.Fatal("gate.Active() must be false after Disengage")
	}
	if wfpMock.closeCount != 2 {
		t.Fatalf("Disengage closeCount = %d, want 2", wfpMock.closeCount)
	}
	// Second Disengage is safe no-op.
	if err := gate.Disengage(); err != nil {
		t.Fatalf("second Disengage failed: %v", err)
	}
	if wfpMock.closeCount != 2 {
		t.Fatalf("second Disengage must be no-op, got closeCount=%d", wfpMock.closeCount)
	}
}

func TestDynamicGateRollbackOnFilterAddError(t *testing.T) {
	wfpMock := &mockWFPBackend{failAddAt: 3}
	tcpMock := &mockTCPBackend{}
	gate := newDynamicGateWithDeps(wfpMock, tcpMock, func(time.Duration) {})

	_, err := gate.Engage(`C:\Program Files\Antigravity\language_server.exe`, []uint32{555})
	if err == nil {
		t.Fatal("expected Engage to fail when filterAdd fails")
	}
	if gate.Active() {
		t.Fatal("gate must remain inactive after failed Engage")
	}
	if wfpMock.txAborts != 1 || wfpMock.closeCount != 1 || wfpMock.freeCalls != 1 || wfpMock.liveBlobs != 0 {
		t.Fatalf("expected clean rollback: aborts=%d close=%d free=%d live=%d",
			wfpMock.txAborts, wfpMock.closeCount, wfpMock.freeCalls, wfpMock.liveBlobs)
	}
}

func TestProbeTargetLoopbackCommandLoop(t *testing.T) {
	ln, err := startEchoListener("127.0.0.1:0")
	if err != nil {
		t.Fatalf("startEchoListener: %v", err)
	}
	defer ln.Close()
	addr := ln.Addr().String()

	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()

	done := make(chan error, 1)
	go func() {
		err := serveProbeCommands(inReader, outWriter)
		_ = outWriter.Close()
		done <- err
	}()

	scanner := bufio.NewScanner(outReader)
	send := func(cmd string) string {
		t.Helper()
		if _, err := fmt.Fprintln(inWriter, cmd); err != nil {
			t.Fatalf("write %q: %v", cmd, err)
		}
		if !scanner.Scan() {
			t.Fatalf("missing reply for %q: err=%v", cmd, scanner.Err())
		}
		return scanner.Text()
	}

	if got := send("OPEN_LOOPBACK " + addr); got != "OK" {
		t.Fatalf("OPEN_LOOPBACK = %q, want OK", got)
	}
	if got := send("PING_LOOPBACK"); got != "OK" {
		t.Fatalf("PING_LOOPBACK = %q, want OK", got)
	}
	if got := send("DIAL_LOOPBACK " + addr); got != "OK" {
		t.Fatalf("DIAL_LOOPBACK = %q, want OK", got)
	}
	if got := send("OPEN_EXTERNAL " + addr); got != "OK" {
		t.Fatalf("OPEN_EXTERNAL = %q, want OK", got)
	}
	if got := send("PING_EXTERNAL"); got != "OK" {
		t.Fatalf("PING_EXTERNAL = %q, want OK", got)
	}
	if got := send("CHECK_EXTERNAL_DEAD"); got != "ALIVE" {
		t.Fatalf("CHECK_EXTERNAL_DEAD while open echo = %q, want ALIVE", got)
	}
	if got := send("QUIT"); got != "OK" {
		t.Fatalf("QUIT = %q, want OK", got)
	}

	_ = inWriter.Close()
	if err := <-done; err != nil {
		t.Fatalf("serveProbeCommands returned error: %v", err)
	}
}
