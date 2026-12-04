export const KIND_IGNORE_SELF = 'IGNORE_SELF';
export const KIND_FATAL_AUTH = 'FATAL_AUTH';
export const KIND_FATAL_QUOTA = 'FATAL_QUOTA';
export const KIND_NETWORK_FAULT = 'NETWORK_FAULT';
export const KIND_SERVER_CAPACITY = 'SERVER_CAPACITY';
export const KIND_NON_NETWORK_EXCLUDED = 'NON_NETWORK_EXCLUDED';
export const KIND_SUCCESS_TURN = 'SUCCESS_TURN';
export const KIND_OTHER = 'OTHER';

const MALFORMED_CALL_RE = /Malformed function call|improperly formatted function call/i;
const FATAL_AUTH_RE = /UNAUTHENTICATED|code 401|PERMISSION_DENIED|code 403|invalid_grant|token expired|login required/i;
const FATAL_QUOTA_RE = /RESOURCE_EXHAUSTED|code 429|quota|rate limit exceeded|usage limit/i;
const SERVER_CAPACITY_RE = /No capacity available for model\b|model is currently overloaded/i;
const NETWORK_FAULT_RE = /API error \(attempt (\d+)\)|UNAVAILABLE|code 50[234]|DEADLINE_EXCEEDED|The stream was interrupted|connection reset|TLS handshake|i\/o timeout|dial tcp|broken pipe/i;
const NETWORK_EOF_RE = /\bEOF\b/;
const ATTEMPT_NUM_RE = /API error \(attempt (\d+)\)/i;

export function classifyLine(convId, rawLine) {
  const trimmed = String(rawLine || '').replace(/^\uFEFF/, '').trim();
  if (!trimmed) return null;

  let rec;
  try {
    rec = JSON.parse(trimmed);
  } catch {
    return null;
  }
  if (!rec || typeof rec !== 'object' || Array.isArray(rec)) return null;

  const errorStr = typeof rec.error === 'string' ? rec.error : '';
  const contentStr = typeof rec.content === 'string' ? rec.content : '';
  let errorText = errorStr;
  if (!errorText && rec.source === 'MODEL' && rec.type === 'GENERIC' && rec.status === 'ERROR') {
    errorText = contentStr;
  }

  const inputTokens = Number(rec.input_tokens || 0) || 0;
  const outputTokens = Number(rec.output_tokens || 0) || 0;
  const cacheReadTokens = Number(rec.cache_read_tokens || 0) || 0;
  const parsedTs = rec.created_at ? Date.parse(rec.created_at) : NaN;

  const ev = {
    kind: KIND_OTHER,
    conversationId: convId,
    stepIndex: Number(rec.step_index || 0) || 0,
    createdAt: Number.isFinite(parsedTs) ? new Date(parsedTs) : new Date(),
    model: rec.model || '',
    inputTokens,
    outputTokens,
    cacheReadTokens,
    totalTokens: inputTokens + outputTokens + cacheReadTokens,
    uncachedTokens: inputTokens + outputTokens,
    attemptNum: 0,
    errorText,
    rawType: rec.type || '',
  };

  const hasMalformed = MALFORMED_CALL_RE.test(errorStr) || MALFORMED_CALL_RE.test(contentStr);

  if (rec.source === 'SYSTEM_SDK' && errorStr.startsWith('[Watchdog')) {
    ev.kind = KIND_IGNORE_SELF;
  } else if (rec.source === 'MODEL' && rec.type === 'PLANNER_RESPONSE' && rec.status === 'DONE') {
    ev.kind = KIND_SUCCESS_TURN;
  } else if (
    (rec.source === 'MODEL' && rec.type === 'GENERIC' && rec.status === 'ERROR') ||
    (hasMalformed && rec.type !== 'USER_INPUT')
  ) {
    ev.kind = KIND_NON_NETWORK_EXCLUDED;
    if (!ev.errorText) ev.errorText = contentStr;
  } else if (rec.source === 'SYSTEM' && rec.type === 'ERROR_MESSAGE') {
    if (FATAL_AUTH_RE.test(errorStr)) {
      ev.kind = KIND_FATAL_AUTH;
    } else if (FATAL_QUOTA_RE.test(errorStr)) {
      ev.kind = KIND_FATAL_QUOTA;
    } else if (SERVER_CAPACITY_RE.test(errorStr)) {
      ev.kind = KIND_SERVER_CAPACITY;
      const m = errorStr.match(ATTEMPT_NUM_RE);
      if (m) ev.attemptNum = parseInt(m[1], 10) || 0;
    } else if (NETWORK_FAULT_RE.test(errorStr) || NETWORK_EOF_RE.test(errorStr)) {
      ev.kind = KIND_NETWORK_FAULT;
      const m = errorStr.match(ATTEMPT_NUM_RE);
      if (m) ev.attemptNum = parseInt(m[1], 10) || 0;
    }
  }

  return ev;
}
