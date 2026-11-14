# gh-slack-notify — spec

Status: M1 (engine), M2 (delivery) and M3 (mini1 deploy) implemented, 2026-11-14. Owner: jflowers.

A small always-on daemon that watches GitHub on my behalf and sends Slack
messages for the handful of events I actually care about, with rules that
differ by org and repo. It runs on mini1 (the fleet's services box, Fedora 44)
and needs nothing installed in any GitHub org.

## 1. Goals

Notify me in Slack when:

| Event | Fires when |
|---|---|
| `mention` | someone @-mentions me (`@jflowers`) in an issue, PR, comment or review, in any repo |
| `comment` | someone comments on an issue or PR **I authored**: conversation comments, inline review comments, and reviews left as "Comment" |
| `changes_requested` | a review on my PR is submitted with "Request changes" |
| `approved` | a review on my PR is submitted with "Approve" |
| `ready_to_merge` | one of my open PRs moves from not mergeable to mergeable (see §4.3) |

And:

- Rules per org and per repo: turn events on or off, send them to different
  places, ignore given authors.
- Config changes take effect without a restart.
- Never send the same event twice, including across restarts.
- Tell me when the notifier itself is broken or offline.

### Non-goals (v1)

- Real-time webhooks. Polling every ~60 s is enough, and webhooks would need
  an app installed in orgs I don't administer.
- Acting on GitHub (marking notifications read, replying, merging). The
  daemon is read-only.
- Multiple users. This is a personal tool with one GitHub account and one
  Slack workspace.
- Notifications for CI failures, review requests, merges and so on. The
  event model makes these easy to add later (§10).

## 2. Architecture

```
            ┌───────────────────── mini1 (systemd) ─────────────────────┐
GitHub ───▶ │ poller ──▶ classifier ──▶ rule engine ──▶ dedupe ──▶ Slack │ ───▶ Slack
 REST +     │   │                                       │               │
 GraphQL    │   └──────────── state (SQLite) ◀──────────┘               │
            │ heartbeat ──────────────────────────────────────────────▶ │ ───▶ healthchecks.io
            └───────────────────────────────────────────────────────────┘
```

One Go binary, one process, one loop:

1. **Poll** two sources (§3).
2. **Classify** what changed into typed events (§4).
3. **Evaluate rules**, which decide whether each event is sent and where it goes (§5).
4. **Dedupe** against state, **send** to Slack, **record** what was sent.
5. **Heartbeat** after each successful cycle.

Go 1.26, matching gh-hud and ghws. TOML config read with BurntSushi/toml, like
gh-hud. State in SQLite through `modernc.org/sqlite` (pure Go, so
`GOOS=linux` cross-compiles from the Mac without cgo).

## 3. GitHub sources

### 3.1 Notifications feed (mentions, comments, reviews)

`GET /notifications?all=true&since=<watermark>` is the change feed: it lists
the threads (issues/PRs) that changed and why I'm subscribed (`reason`: `mention`,
`author`, `comment`, `review_requested`, …).

- `all=true` so a thread I already opened on github.com, which marks it read,
  still shows up.
- Send `If-Modified-Since`. A `304` costs no rate limit. Follow
  `X-Poll-Interval`, which is usually 60 s.
- `reason` only says why I'm subscribed, not what happened. Each changed
  thread is therefore expanded by fetching what's new since its watermark:
  - `GET /repos/{o}/{r}/issues/{n}/comments?since=…`
  - for PRs: `GET /repos/{o}/{r}/pulls/{n}/reviews` (filtered by
    `submitted_at`) and `GET /repos/{o}/{r}/pulls/{n}/comments?since=…`
  - for `reason=mention` with no new comment: the issue/PR body (a mention in
    the opening post)

### 3.2 My open PRs (ready to merge)

GitHub works out mergeability separately for each PR, so asking for it in a
search is slow. With about 80 open PRs, 50-PR pages that included
`mergeStateStatus` and check rollups timed out with HTTP 502. So each cycle
runs two queries:

1. **A cheap search** (100 per page):
   `is:pr is:open author:jflowers archived:false` →
   `isDraft`, `reviewDecision`, labels, and `latestOpinionatedReviews` states.
   This took about 8 s for 77 PRs.
2. **Details** (`nodes(ids:)`, 20 at a time), only for PRs that could be
   ready: not drafts, and approved when `require_approval` is on (§4.3).
   Fetches `mergeable`, `mergeStateStatus`, `headRefOid` and
   `statusCheckRollup.state`. In practice this covered about 5 of 77 PRs.

### 3.3 Auth

**A classic PAT** with scopes `repo` and `notifications`. A fine-grained
token won't work, for two reasons: the Notifications API doesn't accept
fine-grained tokens, and a fine-grained token covers only one resource owner,
while this needs every org. `repo` is broad, but the daemon only ever issues
GET requests (§1). Authorize the token for SAML SSO in any org that enforces
it, or that org's threads will quietly come back empty. At startup, `check`
lists orgs that returned SSO errors.

## 4. Event classification

Each source object (comment, review, PR state) becomes at most **one** event,
and its `id` comes from GitHub (`comment:123`, `review:456`,
`ready:<pr-node-id>:<head-sha>`).

### 4.1 Common filters (before rules)

- Events whose actor is me are dropped (`ignore_self = true`).
- Edits are ignored. Only newly created comments and reviews count.
- Dismissed and pending reviews produce nothing, and neither do their inline
  comments.
- Each cycle re-reads the last 2 minutes, because GitHub can show items late.
  Dedupe drops the repeats. Threads are fetched 6 at a time.
- First run doesn't backfill: watermarks start at "now" unless the daemon is
  started with `--backfill 24h`.

### 4.2 Picking one type when several apply

A single comment can be both a mention and a comment on my PR. Each source
object gets the highest-priority type that applies:

`mention` > `changes_requested` > `approved` > `comment`

A review with N inline comments produces **one** event, with the review body
and "N inline comments" in the message, not N+1 messages.

### 4.3 `ready_to_merge`

This event is edge-triggered: it fires on the transition into "ready" and
re-arms when the PR leaves "ready", for example after a new commit or a
failed check. "Ready" means:

- `isDraft == false`, and
- `mergeable == MERGEABLE` and `mergeStateStatus == CLEAN` (GitHub has
  already applied branch protection, required checks and required reviews),
  and
- the optional extra checks, for repos without branch protection.
  "Approved" means `reviewDecision == APPROVED`. If `reviewDecision` is null,
  which GitHub does whenever branch protection doesn't require reviews (true
  for most of my PRs), it means at least one approval and no change requests
  among the latest opinionated reviews:

```toml
[ready_to_merge]
require_approval = true      # reviewDecision must be APPROVED
require_checks   = true      # statusCheckRollup must be SUCCESS (no checks counts as success)
```

`mergeStateStatus` can be `UNKNOWN` right after a push. Treat that as "no
change" and look again next cycle.

## 5. Configuration and rules

The file is `/etc/gh-slack-notify/config.toml` and holds no secrets. It's
reloaded on SIGHUP and when the file changes. An invalid config is rejected,
the previous config stays active, and an error goes to my DM.

```toml
[github]
user = "jflowers"

[slack]
dm_user = "U0123456789"          # my Slack member ID (profile → ⋯ → Copy member ID)

# Baseline that applies to every event before rules.
[defaults]
events = ["mention", "comment", "changes_requested", "approved", "ready_to_merge"]
route = ["dm"]
ignore_authors = ["*[bot]"]      # glob on GitHub login

[ready_to_merge]
require_approval = true
require_checks = true

# Rules: evaluated top to bottom; every matching rule applies, and for each
# field the LAST matching rule wins. Put broad rules first and narrow ones after.

[[rule]]
name = "complytime goes to its channel"
[rule.match]
orgs = ["complytime"]
[rule.then]
route = ["#gh-complytime"]

[[rule]]
name = "opendatahub: only mentions and reviews"
[rule.match]
orgs = ["opendatahub-io"]
events = ["comment", "ready_to_merge"]
[rule.then]
notify = false

[[rule]]
name = "my own repos: I want the review bots too"
[rule.match]
repos = ["jflowers/*"]
[rule.then]
ignore_authors = []

[[rule]]
name = "mentions in fullsend-ai also go to the team channel"
[rule.match]
orgs = ["fullsend-ai"]
events = ["mention"]
[rule.then]
route = ["dm", "#fullsend"]
```

### 5.1 Match fields (all optional; all given fields must match)

| Field | Type | Matches |
|---|---|---|
| `orgs` | glob list | repo owner |
| `repos` | glob list | `owner/name` |
| `events` | list | event type |
| `kind` | `"issue"` \| `"pr"` | thread type |
| `authors` | glob list | the actor who triggered the event |
| `labels` | list | any label on the issue/PR |
| `draft` | bool | PR draft state |

### 5.2 Then fields

| Field | Effect |
|---|---|
| `notify` | `false` mutes the event |
| `route` | destinations: `"dm"`, `"#channel"`, or a channel ID |
| `ignore_authors` | replaces the active ignore list (evaluated after rules) |
| `quiet_hours` | see §6.3 |

To see what happens to an event, `gh-slack-notify explain <github-url>` prints
the events that URL would produce today, which rules matched each one, and
where each would be routed.

## 6. Slack delivery

### 6.1 App setup (existing Slack app)

- Bot token scopes: `chat:write` (post), `im:write` (open the DM with me).
  Add `chat:write.public` only to post in public channels the bot hasn't
  joined. Otherwise `/invite` the bot to each channel.
- The bot token (`xoxb-…`) is the only Slack secret. No signing secret is
  needed, because nothing calls into this app.

### 6.2 Message format

Block Kit, one message per event, with plain-text fallback:

```
💬 *alice* commented on complytime/complyctl#412 · Add OSCAL export
> I think the export should default to JSON because…   (first ~300 chars)
PR · 2 inline comments · Open on GitHub                 (context line)
```

Prefix per event: 👋 mention · 💬 comment · 🛑 changes requested · ✅ approved ·
🚀 ready to merge. Links go straight to the comment or review anchor. They
are mrkdwn links, not buttons: a button would need Slack interactivity,
which this app doesn't have. GitHub text is escaped, so `<!channel>` in a
comment can't ping anyone. Link unfurling is off.

`thread_by_item = true` (off by default) posts every later event for the same
issue/PR as a reply in the thread under the first message, per destination.

### 6.3 Quiet hours

```toml
[defaults.quiet_hours]
start = "22:00"
end = "07:00"
tz = "America/New_York"
mode = "digest"      # "digest": hold, then send one summary at `end` | "drop"
```

Rules can override quiet hours, for example `quiet_hours = {}` on `mention`
events so they always come through.

## 7. State

SQLite at `/var/lib/gh-slack-notify/state.db`, schema versioned with
`PRAGMA user_version`:

| Table | Purpose |
|---|---|
| `kv` | notifications `since` and `Last-Modified`, first-run time |
| `threads` | per-thread last-seen time |
| `events` | every handled event id (dedupe), plus the outbox: payload, pending flag, attempts, next try |
| `deliveries` | event id × route → Slack channel and `ts` (threading in M4), or the permanent error |
| `pr_ready` | PR node id → last known ready state and head SHA (edge trigger) |
| `held` | events held by quiet hours (M4) |

Rows older than 30 days are pruned, except open PRs and undelivered events.

Delivery is an outbox. A cycle records new events, with their routes and
payload, in the same transaction as the watermarks that found them. After
the commit, each due event is sent route by route, and each success is
recorded immediately. A crash between a send and its record can repeat one
message; nothing is ever lost. A transient failure (5xx, rate limit, network,
bad token) stops the flush to keep order and retries the event with backoff:
30 s doubling to 10 min, or Slack's `Retry-After` if longer. Events still
undelivered after 24 h are dropped with a warning. A permanent failure
(`not_in_channel`, `channel_not_found`, …) drops only that route.

## 8. Operations (mini1)

### 8.1 Service

A systemd **system** unit ([deploy/gh-slack-notify.service](deploy/gh-slack-notify.service)),
so no user session or linger is needed. Its key settings:

```ini
ExecStart=/usr/local/bin/gh-slack-notify run --config /etc/gh-slack-notify/config.toml
ExecReload=/bin/kill -HUP $MAINPID
DynamicUser=yes
StateDirectory=gh-slack-notify
LoadCredential=github-token:/etc/gh-slack-notify/credentials/github-token
LoadCredential=slack-token:/etc/gh-slack-notify/credentials/slack-token
Restart=always
```

It also turns on most of systemd's sandboxing (`ProtectSystem=strict`, no
capabilities, `@system-service` syscalls only, IPv4/IPv6/Unix sockets only,
`MemoryMax=128M`). `~@resources` is left out because the Go runtime calls
`setrlimit` at start.

The tokens sit in root-only files (0600). systemd hands them to the service
in `$CREDENTIALS_DIRECTORY`, so neither jflowers nor anything running as
jflowers on mini1 can read them. With `DynamicUser` the service gets a
throwaway user, so no account has to be created. The config is 0644: it
holds no secrets except the heartbeat URL, which only lets someone ping it.

### 8.2 Deploy

From the Mac, with the [Makefile](Makefile) (`HOST` defaults to `mini1`):

| Target | Does |
|---|---|
| `make deploy` | cross-builds `linux/amd64`, copies the binary and unit, verifies the unit with `systemd-analyze`, installs, and restarts (only once config and tokens exist) |
| `make push-config` | validates `~/.config/gh-slack-notify/config.toml` locally, installs it, and reloads (SIGHUP) |
| `make push-secrets` | copies both tokens from the Mac's Keychain into the root-only credential files, through a 0600 file in `/dev/shm`, never on a command line |
| `make status`, `make logs` | `systemctl status`, `journalctl -f` |

Each target that installs something asks for jflowers' sudo password on
mini1 once. An Ansible role in the dotfiles can take over later if this
becomes part of the OS layer.

### 8.3 Health

- **Dead-man's switch:** after each fully healthy cycle (GitHub read and
  Slack delivery both fine), GET `health.heartbeat_url` (healthchecks.io: 2
  min period, 5 min grace). healthchecks.io's own Slack integration posts if
  the pings stop, which covers mini1 being off, the network being down, the
  process being wedged, or Slack delivery failing.
- **Self-reported errors** go to my DM, at most one per kind per hour
  (`health.alerts = false` turns them off): GitHub rejecting the token (401),
  SAML SSO blocking an org, GitHub failing 5 cycles in a row, the state
  database failing 3 in a row, a route Slack won't post to (with a hint, like
  "invite the bot"), and a config reload that failed.
- **Logs:** journald, structured (`slog` JSON). Example:
  `journalctl -u gh-slack-notify -f`.
- **Backoff:** on GitHub errors, exponential backoff up to 10 min, and
  follow `X-Poll-Interval`; Slack delivery backs off per event (§7).

## 9. CLI

| Command | Does |
|---|---|
| `run` | the daemon |
| `once [--dry-run]` | one cycle; with `--dry-run`, print the messages instead of sending them |
| `check` | validate config, verify both tokens, list SSO-blocked orgs, confirm the DM opens |
| `explain <url>` | show the events and rule decisions for one issue/PR |
| `test-slack [route]` | send a test message to a route |

## 10. Later (not v1)

More event types: `review_requested`, `ci_failed` on my PRs, `merged`,
`assigned`, `team_mention`. Coalescing (approval followed by ready to merge
within a minute becomes one message). Slack buttons such as "snooze this PR",
which would need Slack interactivity and an inbound endpoint (Tailscale
Funnel). A second runtime (cloud worker) behind the same engine.

## 11. Testing

- Rule engine: table tests (event × config → decision), including
  last-match-wins and glob edge cases.
- Classifier: recorded GitHub JSON fixtures (mention plus comment on my PR,
  review with inline comments, approval, `UNKNOWN`→`CLEAN` transitions).
- Delivery: fake Slack server that asserts payloads and threading.
- End to end: `once --dry-run` against my real account before the first
  deploy.

## 12. Milestones

1. **M1 — engine:** poller, classifier, rules, SQLite state, `once --dry-run`,
   `explain`, `check`.
2. **M2 — delivery:** Slack DM and channels, Block Kit messages, the `run`
   loop, hot reload.
3. **M3 — mini1:** systemd unit, `make deploy`, credentials,
   healthchecks.io, self-reported errors.
4. **M4 — polish:** quiet hours and digest, `thread_by_item`.

## 13. Open questions

1. Slack member ID for `dm_user`, and which channels (if any) the starting
   rules should route to.
2. Which orgs enforce SAML SSO, so the PAT can be authorized for each?
3. Default bot handling: is ignoring `*[bot]` everywhere right, or are there
   bots (CodeRabbit, Copilot reviews) whose reviews should count as
   `changes_requested`/`approved`?
4. Should team mentions (`@org/team`) count as `mention` in v1?
5. Threading default: one message per event (current), or a thread per PR?
