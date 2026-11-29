package hookclient

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/murphylaw233/antigravity-watchdog/internal/ipc"
	"github.com/murphylaw233/antigravity-watchdog/internal/state"
)

var (
	emptyJSON           = []byte("{}")[:2:2]
	allowToolJSON       = []byte(`{"decision":"allow"}`)[:20:20]
	terminateSilentJSON = []byte(`{"terminationBehavior":"terminate"}`)[:35:35]
)

type terminateResponse struct {
	InjectSteps         []injectStep `json:"injectSteps"`
	TerminationBehavior string       `json:"terminationBehavior"`
}

type injectStep struct {
	ErrorMessage errorMessage `json:"errorMessage"`
}

type errorMessage struct {
	UserMessage string `json:"userMessage"`
}

type toolDecisionResponse struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

func failOpenForEvent(eventName string) []byte {
	if eventName == "PreToolUse" {
		return allowToolJSON
	}
	return emptyJSON
}

func queryPipeShort(pipeName string, payload ipc.HookPayload, timeout time.Duration) (ipc.Reply, bool) {
	if pipeName == "" {
		return ipc.Reply{}, false
	}
	if timeout <= 0 || timeout > 150*time.Millisecond {
		timeout = 150 * time.Millisecond
	}
	reply, err := ipc.Call(pipeName, ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &payload,
	}, timeout)
	if err != nil || !reply.OK {
		return ipc.Reply{}, false
	}
	return reply, true
}

// Process evaluates a hook stdin payload against the persisted state.json latch and
// (when not locally blocked) the watchdog named pipe, returning the exact stdout JSON.
// Any internal/parse failure when state is not TRIPPED fails open ("{}" for turn/session
// hooks, and `{"decision":"allow"}` for PreToolUse per Antigravity's PreToolUse schema).
func Process(stdin []byte, statePath, pipeName string, timeout time.Duration) []byte {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(stdin, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return emptyJSON
	}

	var payload ipc.HookPayload
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		if bytes.Contains(trimmed, []byte(`"PreToolUse"`)) {
			return allowToolJSON
		}
		return emptyJSON
	}

	st, err := state.Load(statePath)
	if err != nil {
		return failOpenForEvent(payload.HookEventName)
	}

	// Highest priority: global TRIPPED latch works completely offline.
	if st.GlobalState == state.StateTripped {
		switch payload.HookEventName {
		case "PreInvocation", "PostInvocation":
			if payload.ConversationID != "" {
				if reply, ok := queryPipeShort(pipeName, payload, timeout); ok && reply.SuppressInject {
					return terminateSilentJSON
				}
			}
			msg := fmt.Sprintf(
				"[Watchdog 已熔断 | ID:%s] 原因：%s。为避免额度损失已中止所有任务；确认网络正常后请在系统托盘或执行 ag-watchdog unlock 手动解锁。",
				st.TripID, st.TripReason,
			)
			return marshalTerminate(msg)
		case "PreToolUse":
			return marshalToolDecision(ipc.DecisionDeny, "[Watchdog 已熔断] 任务已锁定，请手动解锁后再继续。")
		case "Stop":
			if pipeName != "" {
				_, _ = ipc.Call(pipeName, ipc.Message{Op: ipc.OpHookEvent, Hook: &payload}, timeout)
			}
			return emptyJSON
		default:
			return emptyJSON
		}
	}

	// Second priority: per-conversation soft pause in state.json.
	if payload.ConversationID != "" {
		if paused, ok := st.PausedConversations[payload.ConversationID]; ok {
			switch payload.HookEventName {
			case "PreInvocation", "PostInvocation":
				if reply, ok := queryPipeShort(pipeName, payload, timeout); ok {
					if reply.Decision == ipc.DecisionAllow {
						return emptyJSON
					}
					if reply.SuppressInject {
						return terminateSilentJSON
					}
				}
				msg := fmt.Sprintf(
					"[Watchdog 单任务保护暂停] 原因：%s。该会话已暂停，请在系统托盘确认后解除暂停或追加预算。",
					paused.Reason,
				)
				return marshalTerminate(msg)
			case "PreToolUse":
				return marshalToolDecision(ipc.DecisionDeny, "该任务已触发单任务保护暂停，请确认后解除。")
			case "Stop":
				if pipeName != "" {
					_, _ = ipc.Call(pipeName, ipc.Message{Op: ipc.OpHookEvent, Hook: &payload}, timeout)
				}
				return emptyJSON
			default:
				return emptyJSON
			}
		}
	}

	if pipeName == "" {
		return failOpenForEvent(payload.HookEventName)
	}

	reply, err := ipc.Call(pipeName, ipc.Message{
		Op:   ipc.OpHookEvent,
		Hook: &payload,
	}, timeout)
	if err != nil || !reply.OK {
		return failOpenForEvent(payload.HookEventName)
	}

	switch payload.HookEventName {
	case "PreInvocation", "PostInvocation":
		if reply.Decision == ipc.DecisionTerminate {
			if reply.SuppressInject {
				return terminateSilentJSON
			}
			return marshalTerminate(formatTerminateMessage(reply))
		}
		return emptyJSON
	case "PreToolUse":
		switch reply.Decision {
		case ipc.DecisionDeny:
			return marshalToolDecision(ipc.DecisionDeny, nonEmpty(reply.Reason, "[Watchdog] 工具调用已被拒绝。"))
		case ipc.DecisionForceAsk:
			return marshalToolDecision(ipc.DecisionForceAsk, nonEmpty(reply.Reason, "[Watchdog] 检测到短时间内多次重复相同工具调用，请确认是否继续。"))
		default:
			return allowToolJSON
		}
	default:
		return emptyJSON
	}
}

func formatTerminateMessage(reply ipc.Reply) string {
	if reply.UserMessage != "" {
		return reply.UserMessage
	}
	if reply.TripID != "" {
		return fmt.Sprintf(
			"[Watchdog 已熔断 | ID:%s] 原因：%s。为避免额度损失已中止所有任务；确认网络正常后请在系统托盘或执行 ag-watchdog unlock 手动解锁。",
			reply.TripID, reply.Reason,
		)
	}
	if reply.Reason != "" {
		return fmt.Sprintf("[Watchdog 已拦截] 原因：%s。", reply.Reason)
	}
	return "[Watchdog 已拦截] 任务已中止。"
}

func nonEmpty(val, fallback string) string {
	if val != "" {
		return val
	}
	return fallback
}

func marshalTerminate(userMsg string) []byte {
	resp := terminateResponse{
		InjectSteps: []injectStep{
			{ErrorMessage: errorMessage{UserMessage: userMsg}},
		},
		TerminationBehavior: ipc.DecisionTerminate,
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return emptyJSON
	}
	return data
}

func marshalToolDecision(decision, reason string) []byte {
	data, err := json.Marshal(toolDecisionResponse{
		Decision: decision,
		Reason:   reason,
	})
	if err != nil {
		return emptyJSON
	}
	return data
}
