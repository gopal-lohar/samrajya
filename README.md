# Samrajya

An assistant that works for you on several things at once, built on Claude
Code (or opencode).

You talk to its main session in the terminal, through Remote Control, or on
any of Samrajya's surfaces: Linear today, Telegram, and whatever is added
next. The main session answers and keeps the overview. Work that takes time
goes to worker sessions that run in parallel, each owning one piece of work
and reporting where it was asked. Nothing has to be a ticket. A question in a
chat is answered, and a request from anywhere becomes a piece of work.

What it does today:

- **Linear and Telegram.** It answers in the comment thread or the chat where
  you wrote. On Telegram, questions come with answer buttons, replies can
  carry photos, albums, link buttons and reactions, and it can edit a message
  it sent. "typing…" shows while it answers. The bot menu has /status,
  /waiting, /prs and /stop. People besides you can be let in with less
  privilege (`limitedUserIDs`).
- **Workers in parallel.** It starts as many workers as memory allows
  (`agents.maxWorkers`, `agents.minFreeMemMB`), tells you when a session is
  lost and why, and warns when the host runs low on memory. A worker gets the
  messages for its task even mid-turn, sees what was already said for it, and
  a turn that fails on an error ends and says why.
- **Nothing is lost.** Messages wait in a durable inbox until a session takes
  them, and one that is never taken is handed out again.

- `mahamantri/`: Samrajya's core, in Go. It takes messages from every surface
  into a durable inbox and routes each to the session that owns its work. It
  runs and supervises the sessions, and keeps the tasks, the journal of
  external actions and the brain (Samrajya's memory). See its README.
- `integrations/claude-channel/`: the Samrajya plugin each session loads. It
  attaches the session as its agent, wakes it when messages arrive, and gives
  it its tools.
- `senapati/`: the roles (`main.md`, `worker.md`; `senapati.md` for opencode).
- `scripts/samrajya`: one command to run it (status, restart, deploy, update,
  cutover, rollback).
- `docs/design/`: how it works and why ([agents](docs/design/agents.md),
  [surfaces](docs/design/surfaces.md),
  [self-update](docs/design/self-update.md)).

Samrajya can change itself. Its codebase is a project in its own workspace:
ask it, on any surface, to change how it works, and a worker makes the
change and tests it. Deploying it, or restarting Samrajya, waits for you to
answer `approve R<n>` in that conversation; a deploy that does not come up
is rolled back.
