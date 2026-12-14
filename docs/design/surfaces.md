# Surfaces: Samrajya is not a kanban board

Status: built and tested in the sandbox (see Results). It builds on
[agents.md](agents.md): the inbox, tasks, agents and supervisor stay, and the
parts tied to Linear are removed.

## Why

Agents mode made parallel work structural, but it kept one assumption from
the start of the project: a piece of work *is* a Linear issue.

- Workers are created per Linear issue (`route`).
- `samrajya_reply` can only post on Linear, and `MayReply` checks issues.
- The "still waiting" notes and the status are Linear calls in the server.
- The Linear webhook is the only way anything enters.

Anything else (a chat with the person, a call, a meeting, something said in
the terminal) has nowhere to go but the main session, so the bottleneck
comes back. There are also two ways to run the main session (single-session
mode and agents mode), and that duplication is a large part of why the
system is hard to follow.

Samrajya should be a few guarantees and tools Claude works with, not an
architecture Claude must fit into.

## Model

```text
 surfaces (adapters)              core                                    agents
 ───────────────────              ────                                    ──────
 Linear webhook  ──┐                                                 ┌─ main   (talks to the person)
 Telegram poller ──┼─► Receive ─► inbox + router ─► per-agent feed ──┼─ worker (one per task)
 (later: voice,    │                    │                            └─ worker …
  meetings, Slack) │                    ▼
 Deliver/Notify ◄──┴── reply (journaled) ◄── agent tools: accept, reply, dispatch, update, report …
                                       │
                           supervisor: launch, fence, replace, stop, cap, limits, stuck
```

### Conversation, not issue

Every message from any surface is an **event** in a **conversation**:

| field          | Linear                        | Telegram                     |
|----------------|-------------------------------|------------------------------|
| `conversation` | `linear:<issue uuid>`         | `telegram:<chat id>`         |
| `title`        | `ENG-1: Fix login`            | the chat's title or name     |
| `thread`       | the comment thread's root id  | the message to reply to      |
| `author`, `authorId`, `trusted`, `body`, `url` | as today | the sender |

`trusted` is decided by the adapter from its own allow-list (Linear user ids,
Telegram user ids), not by the core.

### Work, not tickets

A **task** is Samrajya's own record of a piece of work. It may come from a
Linear issue, a Telegram message, the terminal, or nothing at all. It has:

- `conversations`: conversations **routed** to it. Their new messages go to
  its agent.
- `reportTo`: conversations its agent may **reply in** without taking all
  of their messages. A worker dispatched from the person's Telegram chat
  reports there, but the chat keeps going to the main. A reply to a message
  the worker posted still reaches the worker: what an agent posts is indexed
  (`posted` bucket, every message of a reply sent as several, such as an
  album) and a surface's reply-to is routed by it. The reply's text is kept
  for each message too (`posted_text`), so a reply to a file sent without a
  caption still says what it answers.
- `links`: free-form references (an issue identifier, a PR URL) for people
  and agents to follow.

Linear is one place a task can live, not where tasks come from. And not
everything is a task: a message answered on the spot is accepted without
one, and a dispatch takes the messages that asked for the work into the
worker's task.

### Claude decides; code guarantees

**Code guarantees**, whatever any prompt says:

1. Nothing is lost. An event is stored with an owner before it is
   acknowledged to its surface, and stays pending until its owner accepts it.
2. Follow-ups go where the work is. A conversation routed to a task goes to
   that task's agent, reopening a finished task rather than duplicating it.
3. Parallel work runs in parallel. Dispatched work gets a worker of its own,
   started by the supervisor, up to `maxWorkers` at once.
4. The main session stays free. It has no Edit, Write or NotebookEdit, so
   long work can only be dispatched.
5. Sessions are supervised, the main included. A stuck main session is
   reported to the person on their home surface.
6. Usage limits are handled: nothing launches while limited, and the person
   is told why their message waits.

**Claude decides** what a message means: answer it, start new work, or add
it to existing work. It decides through tools (`samrajya_dispatch`,
`samrajya_accept`), not through rules hard-coded per surface.

**Per-surface defaults** cover the common case without asking Claude. Each
adapter declares what a trusted message in a conversation with no task does:

- Linear (`startsWork: true`): a mention on an issue nobody works on starts a
  worker for it at once. An issue is already a unit of work.
- Telegram (`startsWork: false`): the chat is one long conversation with the
  person, so it goes to the main, which answers or dispatches.

This is configuration (`linear.startsWork`, `telegram.startsWork`), not core
code. Each surface's `Policy` also says whether a finished task's conversation
reopens it (Linear: yes, an issue stays one piece of work) or goes back to
the main (a chat), and how long a message may wait before its author is told
why (Linear 15m, Telegram 2m).

### Surface adapters

An adapter is the only code that knows its surface:

```go
// Surface is one place messages come from and replies go to.
type Surface interface {
    Name() string                            // "linear", "telegram"
    // Deliver posts body in conv, in thread if given.
    Deliver(ctx, conv, thread, body string) (Posted, error)
    // Received marks an incoming event as seen (Linear: 👀; Telegram: 👀 reaction).
    Received(ctx, e Event) error
    // Notify tells an event's author something about it (the "still waiting"
    // notes): Linear replies in the thread with an @-mention, Telegram
    // replies to the message.
    Notify(ctx, e Event, text string) error
}
```

Adapters push events in with `Server.Receive(Inbound)`. Optional extras
stay with the adapter. For example, Linear also shows Senapati's status,
which the server asks for through a small optional interface.

The core never imports `linear` or `telegram`. Adding voice or meetings
later means adding an adapter, plus a launcher if it needs a different kind
of agent.

### One way to run it

- Agents mode is the only mode. The single-session path, `keepMain`,
  `restart-main.sh`, takeover and directory-based attachment are deleted.
  Every session, the main included, attaches with its agent id and a
  per-launch secret.
- `mode: claude` (the default) runs the supervisor: a main and its workers
  as Claude Code background sessions.
- `mode: opencode` runs only a main, on an opencode server. Mahamantri keeps
  a fixed secret for it, and there are no workers. Dispatch says workers need
  `mode: claude`. This keeps opencode working without a second launcher.
- Restarting everything is `scripts/samrajya restart`. Switching an
  existing setup over is `scripts/samrajya cutover`, and
  `scripts/samrajya rollback` undoes it, keeping every message received
  meanwhile (the store is marked schema 1 again; schema 2 only adds what the
  old version ignores).

### Delivery: a waiter, not channels

While this was built, Claude Code (2.1.319) began refusing `--channels`
unless an organisation enables them, and dropping channel events silently.
Workers still worked, because their first piece of work is their launch
prompt; but the main never heard of a chat message that arrived after its
launch.

Delivery now uses Claude Code's `asyncRewake` hooks. When a session ends a
turn, its `Stop` hook starts a waiter in the background that long-polls
`/v1/wait`. When messages arrive, the waiter exits 2 with them, and Claude
Code wakes the session with them as input. The session's next turn ends with
a new waiter.

- Each message is handed over once (`Agent.DeliveredSeq`), and handing over
  marks the session in a turn. The waiter reports the previous turn's end
  before it waits, so the two cannot race.
- A newer waiter for an agent replaces an older one.
- A session in a turn does not wait for it to end. After every tool call
  its `PostToolUse` hook asks `/v1/wait` with `now`: what waits is handed
  over at once, without registering a waiter or restarting the turn (so a
  turn that runs too long is still noticed), and the hook gives it to the
  session as `additionalContext`. Turns can run an hour; before this, a
  person was not heard for that hour and got an "in the middle of a step"
  note instead. That note, and the main's "busy" one, are gone: a session
  that is up reads the message within one tool call. A single long tool
  call (a test run) still delays it, so long commands belong in the
  background.
- The hook also runs for tool calls inside a subagent the session started
  (Claude Code's Agent tool). Its output goes to the subagent, which may
  keep it to itself, so the hook takes nothing there: its input names the
  subagent in `agent_id`. A message once went to a subagent this way and
  never reached the session.
- Handed over is not taken as read. A message handed over and not accepted
  within 5 minutes is handed over again, marked "sent again", until it is
  accepted; the first time, the main is told which worker has not taken
  which message. Sessions accept what they are handed first thing, so only
  a lost hand-over (or a slow tool call) gets there.
- If a session is between turns with no waiter while a message has waited
  90s, the supervisor relaunches it with the message in its brief. Delivery
  therefore does not depend on the hook alone.
- A turn that ends on an error runs Claude Code's `StopFailure` hook, not
  `Stop`, so no waiter starts. The plugin reports it as the turn's end with
  the error (`/v1/turn`, `error`, `message`): the session is between turns,
  not busy. The person (for the main) or the main (for a worker) is told
  what Claude Code said, once per distinct error (`Agent.TurnError`, cleared
  by a turn that ends normally). The relaunch above then waits 15 minutes
  instead of 90s, since a sooner one would most likely fail the same way.

### Telegram

- Updates are long-polled, with `deleteWebhook` at start and an explicit
  `allowed_updates`.
- They are stored together with the offset in one transaction, with ids
  `telegram:<chat>:<message>`. A crash between fetching and storing
  re-fetches, and the messages are kept once.
- Only trusted and limited users are heard (private chats, plus listed
  groups). Limited users' messages arrive with `trusted: false` and
  `limited: true`. Others are dropped and logged with their name and user
  id: no reaction, no wake, no usage.
- What a message may direct is one rule, `bridge.Privileged`: only a
  trusted, unlimited author's message reaches a worker, opens or reopens a
  task, answers a request (`approve R<n>`) or is nudged about. Everything
  else goes to the main, which judges it.
- Replies use `reply_parameters` with `allow_sending_without_reply`, as plain
  text, split at 4096 bytes. A rate limit is waited out briefly rather than
  left uncertain.
- Voice notes, audio, photos, video and documents are attachments.
  `samrajya_fetch` saves one for a session to read.
- Each mahamantri needs its own bot token: two pollers steal each other's
  updates (a 409, logged).
- Telegram keeps undelivered updates for 24 hours.

### Later surfaces

A call or a meeting is a conversation owned by an agent of its own kind (a
voice agent cannot wait for a turn to end); that needs a launcher with an
interrupt operation, not a stretched `Surface`. Forum topics could be their
own conversations (`telegram:<chat>:<topic>`).

## Tools (plugin protocol 3)

| tool | who | change |
|---|---|---|
| `samrajya_reply` | all | `conversation`, `thread_id`, `body`, or `react` (an emoji on the message `thread_id` names, on a surface that implements `Reactor`; journaled as `<surface>_reaction`). `buttons` (a question's answers), `links` (up to 2 link buttons, for a result to check) and `edit` (replace an earlier message of the caller's, on a surface that implements `Editor`; journaled as `<surface>_edit`). A worker may reply only in its task's conversations and `reportTo`. |
| `samrajya_dispatch` | main | `title`, `brief`, `conversation`, `thread_id`, `route` (the conversation's new messages go to the worker; default: the surface's `startsWork`), `links`, `event_ids` (the messages that asked for it), `project`. |
| `samrajya_accept` | all | event ids alone accept a message answered on the spot, with no task. |
| `samrajya_fetch` | all | save a file a message carried. |
| `samrajya_create_task` | main | `links` instead of `issue`. |
| `samrajya_take_over` | — | removed. |

The rest are unchanged: accept, update, tasks, status, action intent/result,
memory, agents, message, stop, report.

## Migration

- The store stays at schema 2; the new fields are optional. At start, open
  tasks with no conversation are routed to the Linear issues of their events
  (`LinkOpenIssues`), so follow-ups on work begun in single-session mode do
  not start a second worker.
- Config: `bridge.trustedUserIDs` becomes `linear.trustedUserIDs`.
  `bridge.keepMain` and `agents.enabled` are refused with a message saying
  what replaces them. `telegram:` is new and optional.
- The old plugin (protocol 2) is refused with "update the plugin". The plugin
  is 0.5 or later.

## Acceptance

Go tests, with fake surfaces, a fake launcher and a fake clock:

1. A Linear mention on a new issue starts a worker; a Telegram message goes
   to the main. Both are stored before the surface is acknowledged.
2. The main dispatches from a Telegram message with `route: false`. The
   worker replies in that chat. The chat's next message still goes to the
   main.
3. With `route: true`, the next message goes to the worker.
4. A worker cannot reply in a conversation that is not its own (403).
5. The "still waiting" notes go through `Notify` on the event's own surface.
6. A main stuck past `stuckAfter` is reported on the home conversation.
7. All earlier agents tests, minus the legacy-mode ones.

Live in the sandbox (real Claude Code sessions, fake Linear and fake
Telegram APIs):

A. Two Linear issues and a Telegram "do X" at once: two workers reply on
   Linear, and the main dispatches X and answers on Telegram within a minute.
B. A Telegram follow-up during the work reaches the main; the main relays it
   to the worker with `samrajya_message`.
C. Restarting Mahamantri mid-work: everything reattaches, nothing is
   duplicated, and the Telegram offset is not replayed.

## Results

Go and plugin tests cover acceptance 1-7 plus delivery, the deaf-session
fallback, batch storage with the read position, config migration and store
downgrade. In the sandbox, on Haiku, with fake Linear and Telegram APIs:

- **Main launch and idle wake.** The main launched and attached in 3s. A
  Telegram message to the idle main was answered in the chat 6s later.
- **A.** Two Linear issues and a Telegram request arrived at once:
  - both workers replied in their threads about 17s later;
  - the main acknowledged in Telegram within 2s and dispatched the work;
  - the third worker started when a slot freed;
  - it reported in the chat, with the file verified.
- **B.** A reply to the worker's Telegram message went straight to that
  worker, which made the change in 6s. An unrelated chat message went to
  the main.
- **C.** Mahamantri was restarted while a worker was mid-step:
  - all sessions reattached within 2s;
  - the worker's reply was posted once;
  - no Telegram message was replayed;
  - the waiters reconnected with the new token.
- **D.** The main's waiter was killed. The supervisor relaunched the main
  after about 100s, with the waiting message in its brief, and it was
  answered.
