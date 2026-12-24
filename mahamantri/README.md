# mahamantri

Samrajya's core. It takes messages from every surface into a durable inbox
and routes each to the session that owns its work. It runs those sessions
and supervises them, and it serves them a local, authenticated API for their
tasks, replies, journal and memory. The design is in
[`../docs/design/agents.md`](../docs/design/agents.md) and
[`../docs/design/surfaces.md`](../docs/design/surfaces.md).

## What it guarantees

- **Nothing is lost.** A message is stored, with its owner, before its surface
  is told it arrived. If storing fails, the surface retries. Redeliveries are
  kept once. A message stays pending until its owner accepts it.
- **Follow-ups go where the work is.** A conversation routed to a task goes to
  that task's worker. A reply to something a worker posted goes to that worker.
- **Parallel work runs in parallel.** Each piece of work gets a worker session
  of its own, up to `agents.maxWorkers` at once and while the machine has
  `agents.minFreeMemMB` of memory available.
- **The main session stays reachable.** It has no Edit or Write, so it
  dispatches long work instead of doing it.
- **Sessions are supervised.** Lost sessions are replaced, and failed launches
  are retried, then reported. A session that stops listening is relaunched
  with what waits for it. A main session stuck in one step is reported to you
  in your `home` conversation. A turn that ends on an error (Claude Code
  logged out, the API down) is reported once with what Claude Code said,
  and the session is retried every 15 minutes while messages wait.
- **Usage limits are handled.** Nothing is launched while limited. The people
  waiting are told why, and the work resumes when the limit resets.
- **External actions are journaled.** Every reply (or reaction) is recorded before it is
  posted. One never confirmed is reported as uncertain, to be checked before
  it is retried.

All of it lives in one bbolt file (`bridge.store`), locked so that a second
mahamantri cannot open it.

## Surfaces

A surface is where messages come from and replies go. Each message belongs to
a *conversation* (`linear:<issue>`, `telegram:<chat>`), and each surface has a
policy for new ones:

- **Linear** (`linear:`; on when `signingSecret` is set). A ping is a comment
  that @-mentions Senapati (the bot account) or a reply in a thread it wrote
  in.
  - A trusted person's ping on an issue nobody works on starts a worker for
    it (`startsWork`, default on). An issue is a piece of work.
  - Pings get a 👀, and Senapati's Linear status shows problems.
  - A ping left waiting `nudgeAfter` (15m) is answered with why, when no
    session can read it (offline, queued, at the usage limit).
  - Replies are posted as Senapati, whoever the session's connector belongs
    to.
- **Telegram** (`telegram:`; on when `botToken` is set). A bot you write to.
  - Messages are polled, so no public webhook is needed. Each is stored
    together with the read position, so a restart neither loses nor repeats
    one.
  - No reaction is added: Telegram's read ticks already show a message
    arrived (`receivedEmoji` adds one).
  - Only `trustedUserIDs` and `limitedUserIDs` are heard, in private
    chats, plus any `chatIDs` groups. A limited user's messages arrive
    untrusted: they go to the main session, never to a worker, and cannot
    approve requests. Anyone else is dropped and logged with their user id
    ("not listed"), so to add someone: have them message the bot once, then
    put that id in `limitedUserIDs`.
  - A chat goes to the main session (`startsWork`, default off), which
    answers or dispatches. The worker reports in the chat, and your replies
    to its messages reach it.
  - Sessions write light Markdown, and Telegram shows it: **bold**,
    *italic*, `code`, code blocks, [links](https://example.com), `>`
    quotes (folded when long), `- ` lists as `•`. Headings show as a bold
    line, tables as plain rows. It is sent as Telegram HTML (parse_mode
    HTML) with everything else escaped, in messages, edits and captions;
    if Telegram refuses the formatting, the message goes again as plain
    text, so it is never lost to it. The menu commands' answers use it
    too: a bold title per item and one short line under it.
  - Voice notes, photos and documents arrive as attachments a session can
    fetch. Replies can carry files: several images go as one album, an
    animated GIF or MP4 as an animation that plays in the chat, anything
    else as documents. On Linear, files are uploaded and linked in the
    comment.
  - Messages waiting `nudgeAfter` (2m) are answered with why, when no
    session can read them (offline, queued, at the usage limit).
  - A reply can offer a question's answers as buttons, the recommended one
    green. A press arrives as a reply to that message whose text is the
    button's, from whoever pressed it, under the same rules as a typed
    message; the message then shows only the answer chosen. Requests
    (approve R<n>) come with Approve and Refuse buttons.
  - A reply can carry up to 2 link buttons (Open PR), meant for a final
    result to test or review; a surface without buttons gets them written
    out. A reply can instead `edit` an earlier message of the same session
    (editMessageText), to correct it rather than send a second one.
  - "typing…" shows while a session answers a message in the chat: from
    when the message is handed to the session until the reply, an edit or
    a reaction is posted there. It stops when the main takes the message
    into a task, when the session's turn ends, and after 2 minutes, so it
    never runs during long work.
  - The bot's menu has /status, /waiting, /prs and /stop, answered at once
    by Samrajya from its task list, whatever the sessions are doing; only
    the trusted person's count. /stop tells every worker in the middle of
    a task to stop, pause its task and report where it left it, and the
    main to send one message on where each was left.
  - Samrajya keeps no pinned status board. A board an older release pinned
    in the `home:` chat is unpinned once on start.
  - Use a bot of its own for each mahamantri: two programs polling one bot
    steal each other's messages.
  - Telegram keeps undelivered messages for 24 hours. Messages sent while
    mahamantri was down longer than that are lost.

`home:` names the conversation where Samrajya tells you about itself, for
example `telegram:<your chat id>`.

A new surface is an adapter implementing `bridge.Surface` (see
`bridge/surface.go`, and `linear/surface.go` and `telegram/` for examples),
registered in `main.go` with its policy.

## Sessions

`mode: claude` (the default) runs Claude Code background sessions in
`bridge.mainDirectory`, named `<agents.namePrefix>-<agent>-g<generation>`:

- **The main** talks to you through Remote Control (`agents.remoteControl`)
  and keeps the overview. Its role is
  [`../senapati/main.md`](../senapati/main.md).
- **A worker per task**, with role
  [`../senapati/worker.md`](../senapati/worker.md). It acts only on its own
  task and replies only in its task's conversations; the bridge enforces this.
- `agents.mainArgs` and `agents.workerArgs` are added to the launches, for
  example `["--model", "sonnet"]`.

**How messages reach a session.** Each session's plugin attaches it as its
agent, with a per-launch secret: a replaced session can no longer act. Its
first work comes as its launch prompt. While it works, a hook after every
tool call hands it new messages at once, so it reads them within one tool
call. Between turns, a waiter hook (Claude Code's `asyncRewake`) waits for
new messages and wakes the session with them. Claude Code's channels are not used: an account's policy can switch
them off.

`mode: opencode` runs one main session on an `opencode serve` server, prompted
with each message, with no workers. Its plugin attaches as `main` with the
secret in `<agents.stateDir>/main.secret` (see the plugin's README). In this
mode the main does the work itself, so the parallelism guarantees above do not
apply.

## Changing itself

With `selfUpdate.code` set, sessions may ask (`samrajya_restart`) to deploy a
commit of Samrajya's codebase, restart Samrajya or replace the main session.
The request is posted in the conversation, and only a trusted person's
`approve R<n>` there (typed or its button) starts it; that answer goes to
the session that asked, not to whoever holds the conversation. mahamantri
hands it to `scripts/samrajya` in
a transient systemd unit, which builds and tests the release, switches to it,
restarts, and puts the earlier release back if Samrajya does not come up.
How it went is posted in the conversation. Sessions are denied the commands
that would do it directly. See
[`../docs/design/self-update.md`](../docs/design/self-update.md) for the
layout this needs (the service runs from `releases/`, not a checkout).

## Run

```sh
cp mahamantri.yaml.example mahamantri.yaml   # fill in your surfaces
go build -o mahamantri . && ./mahamantri check mahamantri.yaml
./mahamantri mahamantri.yaml
```

Run it as a systemd user service, then use
[`../scripts/samrajya`](../scripts/samrajya):

- `status`: the service, the sessions and what waits;
- `restart`: sessions reattach by themselves;
- `restart-main`: a new main session;
- `deploy REF`: build and test a commit of the codebase as a release, switch
  to it and restart, rolling back if it does not come up; `update` deploys
  the codebase's HEAD;
- `cutover` and `rollback`: switch a setup from before surfaces to this
  version, and undo it.

Stopping mahamantri never stops the sessions. They reattach when it is back,
and messages that arrive meanwhile are redelivered by their surface.

**When it goes down.** As a user service mahamantri ends with the user's
service manager (`user@UID.service`), which systemd does not start again by
itself. [`../scripts/samrajya-guard`](../scripts/samrajya-guard) does, from a
system timer: twice a minute it starts the user manager if it is down, and
mahamantri if it has been down for 30 seconds, also after a reboot. It only
starts things, so it does not help with a mahamantri that runs but hangs.

```sh
sudo scripts/samrajya-guard install USER   # and: sudo samrajya-guard uninstall
sudo samrajya-guard pause                  # before stopping mahamantri on purpose; then resume
journalctl -t samrajya-guard               # what it did
```

Sessions' own shells refuse to kill the user manager, mahamantri and the
sessions ([`../scripts/worker-shell.sh`](../scripts/worker-shell.sh), set as
`BASH_ENV` at launch). It is a guard against mistakes: other ways to send a
signal go around it.

On each start mahamantri writes the bridge's address and a fresh token to
`bridge.discoveryFile` (default `$XDG_STATE_HOME/samrajya/bridge.json`),
readable only by you.

## The workspace

`workspace:` is the directory that holds the projects, one per directory. How
each project is worked on belongs in that project's own instruction files, not
in Samrajya. This covers worktrees, dependencies, services and branches.

## Memory (the brain)

`brain:` is a directory of short markdown notes, one per fact worth knowing next
time: a person's standing instructions, facts in neither the code nor the
conversations, problems that keep coming back. `INDEX.md` lists them. Sessions
read and write them through the bridge (`samrajya_memory`, `samrajya_remember`,
`samrajya_forget`), and they are plain files you can edit too. It is kept small
on purpose: notes under 1,500 bytes, at most 50.
