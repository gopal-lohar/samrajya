import { Bridge, BridgeError, type Agent } from './bridge.js';

// Claude Code's StopFailure hook, run as `server.mjs --stop-failure` with the
// hook's JSON on stdin when a turn ends on an error instead of its Stop hook.
// It tells mahamantri the turn ended and what Claude Code said (logged out,
// usage limit, API down), so the session is not taken for busy and the
// person hears why it cannot work. A usage limit is also reported as such:
// mahamantri tells the people waiting, launches nothing until the limit
// resets, and then resumes the work. Only Samrajya's agents report.

export interface StopFailure {
  cwd?: string;
  error?: string;
  error_details?: string;
  last_assistant_message?: string;
}

export async function reportStopFailure(input: StopFailure, bridge: Bridge, agent?: Agent): Promise<boolean> {
  if (!agent) return false;
  const error = input.error || 'unknown';
  if (error === 'rate_limit') {
    await bridge.request('POST', '/v1/limit', {
      message: input.last_assistant_message ?? '', details: input.error_details ?? '', agent: agent.id, secret: agent.secret,
    });
  }
  await reportTurn('end', bridge, agent, { error, message: input.last_assistant_message || input.error_details || '' });
  return true;
}

/**
 * Claude Code's UserPromptSubmit and Stop hooks, run as `server.mjs --turn
 * start|end`: tell mahamantri when this agent's turns start and end, so it
 * can tell a long step from a stuck or idle session. Only Samrajya's agents
 * report.
 */
export async function reportTurn(state: 'start' | 'end', bridge: Bridge, agent?: Agent,
  failure?: { error: string; message: string }): Promise<boolean> {
  if (!agent) return false;
  await bridge.request('POST', '/v1/turn', { agent: agent.id, secret: agent.secret, state, ...failure }, AbortSignal.timeout(failure ? 15000 : 5000));
  return true;
}

/**
 * The waiter: Claude Code runs it (`server.mjs --wait`) in the background
 * whenever this agent's session ends a turn, as an asyncRewake hook. It
 * waits for messages mahamantri routed to this agent and, when some arrive,
 * writes them out and returns 2, which wakes the session with them. It
 * returns 0 - waking nobody - when a newer waiter replaced it or this
 * session was replaced. Mahamantri hands each message over once.
 */
export async function waitForEvents(bridge: Bridge, agent: Agent | undefined, write: (text: string) => void,
  opts: { seconds?: number; retryMs?: number; signal?: AbortSignal } = {}): Promise<number> {
  if (!agent) return 0;
  const seconds = opts.seconds ?? 240;
  while (!opts.signal?.aborted) {
    try {
      const out = await bridge.request<{ events?: number; text?: string; superseded?: boolean }>('POST', '/v1/wait',
        { agent: agent.id, secret: agent.secret, seconds }, AbortSignal.timeout((seconds + 20) * 1000));
      if (out.superseded) return 0;
      if (out.events && out.text) {
        write(out.text);
        return 2;
      }
    } catch (error) {
      if (error instanceof BridgeError && error.status === 403) return 0;
      // mahamantri is restarting or unreachable: keep waiting.
      await new Promise((r) => setTimeout(r, opts.retryMs ?? 5000));
    }
  }
  return 0;
}

/**
 * The check inside a turn: Claude Code runs it (`server.mjs --poll`) after
 * every tool call, as a PostToolUse hook. It takes what waits for this agent
 * at once, without waiting, so a session that works for an hour still hears
 * a person within one tool call. Returns the messages, or '' for none.
 */
export async function checkMidTurn(bridge: Bridge, agent: Agent | undefined, timeoutMs = 4000, input = ''): Promise<string> {
  if (!agent || inSubagent(input)) return '';
  const out = await bridge.request<{ events?: number; text?: string }>('POST', '/v1/wait',
    { agent: agent.id, secret: agent.secret, now: true }, AbortSignal.timeout(timeoutMs));
  return out.events && out.text ? out.text : '';
}

/**
 * Whether a hook call comes from a subagent the session started (Claude
 * Code's Agent tool): its input names the subagent in agent_id. What the
 * hook prints there goes to the subagent, not to the session, so messages
 * are not taken there: the session's own next tool call, or its waiter,
 * takes them.
 */
export function inSubagent(input: string): boolean {
  try {
    const parsed: unknown = JSON.parse(input);
    return typeof parsed === 'object' && parsed !== null && Boolean((parsed as { agent_id?: unknown }).agent_id);
  } catch {
    return false;
  }
}

/** What the PostToolUse hook prints to put messages in front of the session. */
export function midTurnOutput(text: string): string {
  return JSON.stringify({
    hookSpecificOutput: {
      hookEventName: 'PostToolUse',
      additionalContext: `Samrajya: new messages for you, arrived while you work. Deal with them now, before you go on.\n\n${text}`,
    },
  });
}
