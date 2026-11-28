//go:build windows

package wfp

import "golang.org/x/sys/windows"

// WFP session, sublayer, filter, and condition flags from fwpmtypes.h / fwptypes.h.
const (
	FWPM_SESSION_FLAG_DYNAMIC uint32 = 0x00000001

	FWPM_SUBLAYER_FLAG_NONE uint32 = 0x00000000
	FWPM_FILTER_FLAG_NONE   uint32 = 0x00000000
	FWP_FILTER_FLAG_NONE    uint32 = 0x00000000

	FWP_CONDITION_FLAG_IS_LOOPBACK uint32 = 0x00000001
)

// FWP_MATCH_TYPE enum values from fwptypes.h.
const (
	FWP_MATCH_EQUAL                  uint32 = 0
	FWP_MATCH_GREATER                uint32 = 1
	FWP_MATCH_LESS                   uint32 = 2
	FWP_MATCH_GREATER_OR_EQUAL       uint32 = 3
	FWP_MATCH_LESS_OR_EQUAL          uint32 = 4
	FWP_MATCH_RANGE                  uint32 = 5
	FWP_MATCH_FLAGS_ALL_SET          uint32 = 6
	FWP_MATCH_FLAGS_ANY_SET          uint32 = 7
	FWP_MATCH_FLAGS_NONE_SET         uint32 = 8
	FWP_MATCH_EQUAL_CASE_INSENSITIVE uint32 = 9
	FWP_MATCH_NOT_EQUAL              uint32 = 10
	FWP_MATCH_PREFIX                 uint32 = 11
	FWP_MATCH_NOT_PREFIX             uint32 = 12
)

// FWP_DATA_TYPE enum values from fwptypes.h.
const (
	FWP_EMPTY                         uint32 = 0
	FWP_UINT8                         uint32 = 1
	FWP_UINT16                        uint32 = 2
	FWP_UINT32                        uint32 = 3
	FWP_UINT64                        uint32 = 4
	FWP_INT8                          uint32 = 5
	FWP_INT16                         uint32 = 6
	FWP_INT32                         uint32 = 7
	FWP_INT64                         uint32 = 8
	FWP_FLOAT                         uint32 = 9
	FWP_DOUBLE                        uint32 = 10
	FWP_BYTE_ARRAY16_TYPE             uint32 = 11
	FWP_BYTE_BLOB_TYPE                uint32 = 12
	FWP_SID                           uint32 = 13
	FWP_SECURITY_DESCRIPTOR_TYPE      uint32 = 14
	FWP_TOKEN_INFORMATION_TYPE        uint32 = 15
	FWP_TOKEN_ACCESS_INFORMATION_TYPE uint32 = 16
	FWP_UNICODE_STRING_TYPE           uint32 = 17
	FWP_BYTE_ARRAY6_TYPE              uint32 = 18
	FWP_SINGLE_DATA_TYPE_MAX          uint32 = 0xFF
	FWP_V4_ADDR_MASK                  uint32 = 0x100
	FWP_V6_ADDR_MASK                  uint32 = 0x101
	FWP_RANGE_TYPE                    uint32 = 0x102
)

// FWP_ACTION_TYPE constants from fwptypes.h.
const (
	FWP_ACTION_FLAG_TERMINATING     uint32 = 0x00001000
	FWP_ACTION_FLAG_NON_TERMINATING uint32 = 0x00002000
	FWP_ACTION_FLAG_CALLOUT         uint32 = 0x00004000

	FWP_ACTION_BLOCK  uint32 = 0x00000001 | FWP_ACTION_FLAG_TERMINATING
	FWP_ACTION_PERMIT uint32 = 0x00000002 | FWP_ACTION_FLAG_TERMINATING
)

// RPC authentication service constants used by FwpmEngineOpen0.
const (
	RPC_C_AUTHN_WINNT   uint32 = 10
	RPC_C_AUTHN_DEFAULT uint32 = 0xFFFFFFFF
)

// Verified WFP layer and condition GUIDs from Windows SDK fwpmu.h.
var (
	// FWPM_LAYER_ALE_AUTH_CONNECT_V4: {c38d57d1-05a7-4c33-904f-7fbceee60e82}
	FWPM_LAYER_ALE_AUTH_CONNECT_V4 = windows.GUID{
		Data1: 0xc38d57d1,
		Data2: 0x05a7,
		Data3: 0x4c33,
		Data4: [8]byte{0x90, 0x4f, 0x7f, 0xbc, 0xee, 0xe6, 0x0e, 0x82},
	}

	// FWPM_LAYER_ALE_AUTH_CONNECT_V6: {4a72393b-319f-44bc-84c3-ba54dcb3b6b4}
	FWPM_LAYER_ALE_AUTH_CONNECT_V6 = windows.GUID{
		Data1: 0x4a72393b,
		Data2: 0x319f,
		Data3: 0x44bc,
		Data4: [8]byte{0x84, 0xc3, 0xba, 0x54, 0xdc, 0xb3, 0xb6, 0xb4},
	}

	// FWPM_CONDITION_ALE_APP_ID: {d78e1e87-8644-4ea5-9437-d809ecefc971}
	FWPM_CONDITION_ALE_APP_ID = windows.GUID{
		Data1: 0xd78e1e87,
		Data2: 0x8644,
		Data3: 0x4ea5,
		Data4: [8]byte{0x94, 0x37, 0xd8, 0x09, 0xec, 0xef, 0xc9, 0x71},
	}

	// FWPM_CONDITION_FLAGS: {632ce23b-5167-435c-86d7-e903684aa80c}
	FWPM_CONDITION_FLAGS = windows.GUID{
		Data1: 0x632ce23b,
		Data2: 0x5167,
		Data3: 0x435c,
		Data4: [8]byte{0x86, 0xd7, 0xe9, 0x03, 0x68, 0x4a, 0xa8, 0x0c},
	}

	// FWPM_CONDITION_IP_REMOTE_ADDRESS: {b235ae9a-1d64-49b8-a44c-5ff3d9095045}
	FWPM_CONDITION_IP_REMOTE_ADDRESS = windows.GUID{
		Data1: 0xb235ae9a,
		Data2: 0x1d64,
		Data3: 0x49b8,
		Data4: [8]byte{0xa4, 0x4c, 0x5f, 0xf3, 0xd9, 0x09, 0x50, 0x45},
	}
)
