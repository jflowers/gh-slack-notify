# gh-slack-notify — spec

Status: M1–M4 implemented (engine, delivery, mini1 deploy via mise + chezmoi, quiet hours and threading), 2026-11-14. Owner: jflowers.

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
| `needs_maintainer` | one of my open PRs waits only on an approval; opt-in, nudges maintainers (see §4.3a) |
| `review_requested` | someone requests my review on an open PR, or requests it again after I've reviewed (see §4.4) |
| `merged` | someone else merges one of my PRs, or auto-merge or a merge queue I turned on does (see §4.5) |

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
- Notifications for CI failures, assignments and so on. The event model
  makes these easy to add later (§10).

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

### 4.3a `needs_maintainer`

Opt-in: it isn't in the default `defaults.events`, because it pings other
people. A rule turns it on and routes it to a channel. It fires when one of
my open PRs waits only on an approval:

- not a draft, not approved, no change requests (when branch protection
  gives a `reviewDecision`, only `CHANGES_REQUESTED` counts: a change
  request GitHub ignores, say from a bot without write access, doesn't
  hold up the merge or the nudge; without one, any reviewer's latest
  change request counts), no unresolved review
  threads (from anyone, bots included: repos like fullsend-ai/fullsend
  require them resolved, and GitHub reports that block as `BLOCKED` just
  like a missing review),
- `mergeable == MERGEABLE` and the required checks green (or none
  required). Only checks with `isRequired` count, so an optional check
  failing doesn't hold the nudge back; a required status that hasn't
  reported yet (rollup `EXPECTED`) does. A PR with over 100 checks falls
  back to the whole rollup;
- every required check present. GitHub creates an Actions job only once
  the jobs it `needs` have finished, so a required job such as a matrix's
  summary leaves no trace until then: on fullsend-ai/fullsend#10257 the
  required `behaviour-github-emulator` appeared 13 minutes after the PR
  opened, and failed. The required names come from the repo's rules for
  the PR's base branch (`GET /repos/{o}/{r}/rules/branches/{b}`, plus
  classic protection from `GET /repos/{o}/{r}/branches/{b}`; neither needs
  admin), read only for a PR that would otherwise be nudged to some route
  (a nudge no rule routes is never looked up), and cached per repo and
  branch for an hour. A private repo on a free plan has no branch rules
  (GitHub answers 403 "Upgrade to GitHub Pro…"), so there only classic
  protection counts. A name with no check by that name yet holds the
  nudge. With the names known, checks that aren't required don't hold
  the nudge, even while they run: GitHub merges without them, and one can
  hang. On fullsend-ai/agents#2398 an optional `dispatch / Route` job
  stayed `in_progress` for hours after its workflow run had completed;
- only if the required names can't be read (logged once an hour) or the
  PR has over 100 checks: no check of any kind, required or not, still
  queued or running (or, past 100 checks, a rollup that isn't
  `PENDING`). A running check might then be a required one not yet known
  as such: fullsend-ai/fullsend#10257 was nudged 90 s after it opened,
  once its three visible required checks were done, while the fourth was
  yet to appear; and
- `reviewDecision == REVIEW_REQUIRED` with `mergeStateStatus == BLOCKED`
  (branch protection wants a review), or `reviewDecision` null with
  `mergeStateStatus == CLEAN` while `[ready_to_merge] require_approval` is on.

The message is picked from a set of playful templates (stable per event)
and mentions `<!subteam^mention_group|@mention_name>`; the fallback text
carries the mention too, so the group is notified. A PR is nudged at most
once per `remind_after` (default 24h; `0s` means once ever), whether it
stays waiting or drops out and comes back after a push. State is in
`pr_nudges`. PRs already waiting the first time the feature runs (even on a
notifier that has run for months) are recorded without a nudge; they get
a reminder after `remind_after` if still waiting.

Nudges never go into a quiet-hours digest: a digest mentions no one, and a
nudge held overnight would set its next reminder at night as well. While
the event's quiet hours (after rules) are in force, a due nudge is simply
not sent and nothing is recorded, so the first poll after they end sends
it as a normal message, pings included. Reminders that come due at night
move to the morning the same way. A rule with `quiet_hours = {}` lets
nudges go out any time. Turning it on also fetches merge details for unapproved
PRs (about 4 extra `nodes` queries per cycle for 70 PRs).
With `author_slack_id` set, the message also mentions me (`<@U…>`), so I
get the notification and follow any thread the maintainers start.

The maintainers usually live in another workspace than my DMs (work's
Enterprise Slack), so a nudge goes to a route into that workspace, one of:

- `<workspace>:<channel>` (`work:#forum-fullsend-ai` or `work:C0123ABCD`):
  posted with that workspace's own bot token (`chat:write`, invited to the
  channel), a secret resolved like the tokens (credential
  `slack-token-<workspace>`, `$SLACK_BOT_TOKEN_<WORKSPACE>`, Keychain
  account `slack-token-<workspace>`). Its posts have a `ts`, so they thread
  and can be struck through (below).
- `webhook:<name>`: an incoming webhook bound to one channel, its URL a
  secret resolved the same way (credential `webhook-<name>`,
  `$SLACK_WEBHOOK_<NAME>`, Keychain account `webhook-<name>`). Webhook
  posts report no `ts`, so they never thread and can't be edited.

#### Striking through settled nudges

Once a nudged PR is merged or closed, its nudges are edited
(`chat.update`) to the ask struck through, then "✅ Merged, thanks!" or
"🚪 Closed without merging", rather than deleted: deleting a message with
replies leaves a "This message was deleted" stub in the thread. The edit
names the group and me as plain text, so it pings no one.

- Each cycle, after the open-PR search succeeds, PRs with nudges still to
  strike that the search no longer lists are read one by one
  (`GitHub.PullRequest`). `MERGED` or `CLOSED` marks their nudges
  (`deliveries.strike`); a PR still `OPEN` (the search missed it) is left
  for the next cycle; one GitHub answers 404 for is given up.
- Only nudges posted with a bot token count: webhook posts are never
  looked up.
- The flush edits marked nudges after the outbox, while Slack is
  answering. A transient failure waits for the next flush; one that won't
  fix itself (`message_not_found`, `cant_update_message`,
  `edit_window_closed`, …) gives that message up with a warning. Edited
  and given-up nudges get `deliveries.struck_at`.

```toml
[needs_maintainer]
mention_group = "S0123ABCD"
mention_name  = "fullsend-maintainers"
remind_after  = "24h"
summary       = true             # optional: an AI summary of the PR
summary_model = "gpt-5.4-mini"   # the API's model ID
```

#### Nudges by hand

`gh-slack-notify nudge <pr>` nudges the maintainers about a PR now (gh-hud's
"Nudge Maintainers…" runs it over ssh on mini1). The command holds no
tokens: on the server they are the service's systemd credentials alone. So
it files a request in the state database (`nudge_requests`) and the daemon
sends it: while it waits between polls, the daemon looks for requests every
3 s. The command waits for the outcome (`--wait`, default 1m) and reports
`sent`, `queued` (in the outbox, Slack failing), `open` (the daemon hasn't
picked it up: is it running?) or `failed`, with why.

- It goes where the rules route `needs_maintainer` for the PR's repo; with
  no such route it fails at once, before asking the daemon.
- You asked, so the PR's merge state doesn't hold it (only drafts, closed
  and merged PRs are refused), and neither do quiet hours.
- It resets the automatic reminder: the next one is `remind_after` after
  it, if the PR still waits only on an approval.
- A request the daemon hasn't reached within 10 minutes fails rather than
  ping the maintainers long after you asked; an open request for the same
  PR is reused, not doubled.

`nudge --status <pr>` says when the PR was last nudged (by hand or not,
and where), how many times within the 30 days of events kept, whether a
nudge is waiting, where one would go now, and the soonest the next
automatic reminder could come. With `--json` both forms print JSON, which
gh-hud reads (`NudgeStatus`, `NudgeResult` in `cmd/gh-slack-notify/nudge.go`;
fields are only ever added).

#### PR summary

With `summary = true`, each nudge quotes a short summary of the PR (one to
three sentences on what it changes and why), so maintainers can tell at a
glance whether it's theirs to approve. It comes from one call to an
OpenAI-compatible chat completions API: `summary_api_url` (default EnMaaS,
`https://api.enmaas.devshift.net/v1`) plus `/chat/completions`, with
`summary_model`.

- The notifier fetches the PR's title, description and diff (the diff cut
  at 80 KiB) and sends them, with a fixed system prompt
  (`internal/summary/prompt.md`) that treats them as data. The model gets
  no tools and nothing else.
- The API key is its own secret, `summary-api-key`, resolved like the
  tokens (systemd credential `summary-api-key`, `$SUMMARY_API_KEY`,
  Keychain account `summary-api-key`). Nothing else is started, so the
  service's sandbox needs only HTTPS out to one more host.
- The answer's reasoning is dropped (`content` only, and any
  `<think>…</think>`), and it's tidied to one plain line of at most 400
  characters and Slack-escaped, so it can't mention anyone.

The summary is made when the nudge is sent, not in the poll cycle, so a
slow model holds no transaction open, and it's saved in the outbox
payload: a retry sends the same text without asking again, and a reminder
gets a fresh summary of the PR as it then stands. A call that fails or
passes `summary_timeout` (default 2m) is logged and the nudge goes without
a summary. `gh-slack-notify summarize <pr>` prints the summary a nudge
would carry; `check` says where the key comes from.

### 4.4 `review_requested`

Each cycle, one GraphQL search finds open PRs with
`user-review-requested:<me>` (direct requests), or `review-requested:<me>`
with `[review_requested] include_teams = true` (also teams I'm in, e.g.
CODEOWNERS; needs the `read:org` scope to read team names). Each PR's
latest `ReviewRequestedEvent` gives who asked and when; GraphQL names bots
without `[bot]`, so it's added to match the REST logins `ignore_authors`
uses.

It's edge-triggered like `ready_to_merge`, with state in `review_requests`:

- A PR that appears in the search fires once. Its event ID includes the
  request time, so the same request never fires twice.
- A PR that leaves the search (I reviewed, the request was withdrawn, or the
  PR closed) is forgotten, so a later re-request fires again. So does a
  newer request while it's still pending.
- The first time the feature runs, requests already pending are recorded
  quietly (unless `--backfill` covers them), so turning it on doesn't flood
  the DM.
- If no default or rule can ever send `review_requested`, the search is
  skipped.

The actor is whoever made the request, so `authors` and `ignore_authors`
apply to the requester; `ThreadAuthor` is the PR's author.

### 4.5 `merged`

Each cycle, one GraphQL search finds my PRs with `is:merged
merged:>=<since>`, where `since` is the previous poll less an hour
(`MergedOverlap`): GitHub's search index can lag a merge by minutes, and the
seen-event check makes the overlap free. The watermark (`merged_since`)
only moves after a successful search, so an outage loses nothing.

- The event ID is `merged:<PR node ID>`; a PR merges once.
- The actor is whoever merged (`mergedBy`; bots get `[bot]` as in §4.4).
  Merges I did myself are dropped like my other actions (`ignore_self`),
  except ones GitHub made later on my behalf: auto-merge I turned on, or a
  merge queue I added the PR to. GitHub credits those to me as `mergedBy`,
  but they happen after I've moved on, so they're news. They show as
  "o/r#9 … was merged (auto-merge)" or "(merge queue)".
- `[merged] include_self = true` keeps every merge of my PRs, including
  ones I (or an agent or script using my account) clicked. GitHub can't tell
  those apart, so it's all or nothing. They show as "o/r#9 … was merged".
- How it merged comes from the PR's last auto-merge and merge-queue timeline
  events: `AutoMergeEnabledEvent` still in effect → auto-merge;
  `AddedToMergeQueueEvent`, or `RemovedFromMergeQueueEvent` with reason
  `merged` → merge queue; auto-merge turned off or the PR dequeued for any
  other reason → I clicked merge myself.
- The first run only sets the watermark (and `merged_start`, which the
  overlap never reaches before), unless `--backfill` covers older merges.
- If no default or rule can ever send `merged`, the search is skipped.
- With `thread_by_item`, the message goes under the PR's existing thread.

## 5. Configuration and rules

The file is `~/.config/gh-slack-notify/config.toml` and holds no tokens. It's
reloaded on SIGHUP (on mini1, chezmoi restarts the service when it changes).
An invalid config is rejected on reload, the previous config stays active,
and an error goes to my DM.

```toml
[github]
user = "jflowers"

[slack]
dm_user = "U0123456789"          # my Slack member ID (profile → ⋯ → Copy member ID)

# Baseline that applies to every event before rules.
[defaults]
events = ["mention", "comment", "changes_requested", "approved", "ready_to_merge", "review_requested", "merged"]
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
| `titles` | glob list | the issue/PR title (globs are anchored, so use `*` for "starts with") |

### 5.2 Then fields

| Field | Effect |
|---|---|
| `notify` | `false` mutes the event |
| `route` | destinations: `"dm"`, `"#channel"`, a channel ID, `"webhook:<name>"`, or `"<workspace>:<channel>"` (another workspace's channel, with its own bot token) |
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

`slack.thread_by_item = true` (off by default) posts every later event for
the same issue/PR as a reply under the first message about it, per
destination. The root is the earliest single message recorded for that item
and route, so threads last as long as the 30-day dedupe history; a digest
never becomes a root. Caveat: Slack only notifies you of replies in threads
you follow, and you don't automatically follow a bot's DM thread, so later
events can arrive silently. That's why it's off by default.

### 6.3 Quiet hours

```toml
[defaults.quiet_hours]
start = "22:00"
end = "07:00"
tz = "America/New_York"
mode = "digest"      # "digest": hold, then send one summary at `end` | "drop"
```

The window is checked when an event is first seen. Overnight windows (start
after end) are supported; `mode` defaults to `digest`.

- **digest:** the event goes into the outbox held until `end`. When the
  window ends, everything held for a route goes out as one message: a
  header ("🌙 While you were away: 7 GitHub events on 3 items"), then one line
  per issue/PR listing what happened, each linked to its comment or review
  (up to 40 events; the rest are counted). If Slack is down at that point,
  the digest retries like any other message.
- **drop:** the event is recorded as muted ("quiet hours"), so it's never
  sent.

Rules can override quiet hours with `then.quiet_hours`: a full table
replaces the window, and an empty one (`quiet_hours = {}`) turns it off, for
example on `mention` events so they always come through. `once --dry-run`
shows held events as "held for the digest at …".

## 7. State

SQLite at `~/.local/state/gh-slack-notify/state.db` (the unit's
`StateDirectory`), schema versioned with
`PRAGMA user_version`:

| Table | Purpose |
|---|---|
| `kv` | notifications `since` and `Last-Modified`, first-run time |
| `threads` | per-thread last-seen time |
| `events` | every handled event id (dedupe), plus the outbox: payload, pending flag, attempts, next try |
| `deliveries` | event id × route → Slack channel and `ts` (threading in M4), or the permanent error; for nudges, whether and when they were struck through |
| `pr_ready` | PR node id → last known ready state and head SHA (edge trigger) |
| `review_requests` | PR node id → open request for my review and when it was made (edge trigger) |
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

mini1 runs it the way the fleet runs herdr: a systemd **user** unit managed
by chezmoi, under jflowers (linger, set by Ansible, keeps it running with
no login). Everything lives in the dotfiles repo:

| Piece | Where (dotfiles) | Notes |
|---|---|---|
| Binary | `dot_config/mise/config.toml`: `"go:github.com/jflowers/gh-slack-notify/cmd/gh-slack-notify" = "0.1.0"` | built from source like ghws (private repo, `GOPRIVATE`); on every fleet machine, which also gives the hub `explain` and `check` |
| Unit | `dot_config/systemd/user/gh-slack-notify.service` | mini1 only; `bash -lc` for mise's PATH, like herdr |
| Config | `dot_config/gh-slack-notify/config.toml` | mini1, hub and workstation |
| Tokens | `secrets/gh-slack-notify.age` (`GITHUB_TOKEN`, `SLACK_BOT_TOKEN`) | age-encrypted to mini1 plus the machines that edit it |
| Apply | `run_onchange_after_35-gh-slack-notify.sh.tmpl` | mini1 only; re-encrypts the tokens with `systemd-creds` and restarts when the unit, pin, config or secret changes |

**Tokens.** On mini1 the apply script decrypts the age file and re-encrypts
each token with `systemd-creds --user encrypt`, which binds it to mini1's
host key (no TPM on a 2014 Mac mini) and to jflowers. The unit loads them
with `LoadCredentialEncrypted=` into `$CREDENTIALS_DIRECTORY`, so no
plaintext token is stored on mini1, and the `.cred` files are useless on
any other machine or in a backup. Anything running as jflowers on mini1 can
still ask systemd to decrypt them; that's accepted because mini1 runs no
agents. A root-owned system service would be the only way to hide them from
jflowers. Needs systemd 256 or later (user-scoped credentials).

### 8.2 Deploy and change

- **New version:** tag `vX.Y.Z` here, bump the pin in the dotfiles, commit.
  gh-hud's fleet coordinator rolls it out like any other pin (`chezmoi
  update` → `mise install`), and the apply script restarts the service.
- **Config change:** edit `dot_config/gh-slack-notify/config.toml` in the
  dotfiles and commit; the same rollout restarts the service on mini1.
- **Token change:** `secrets/encrypt.sh edit gh-slack-notify`, commit.
- **Watch it:** `ssh mini1 journalctl --user -u gh-slack-notify -f`.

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
| `summarize <pr>` | print the AI summary a nudge about the PR would carry |
| `nudge [--status] [--json] [--wait 1m] <pr>` | have the daemon nudge the maintainers about a PR now; `--status` says when it was last nudged (§4.3a) |
| `test-slack [--nudge <pr> [--model id]] [route]` | send a test message to a route; with `--nudge`, a needs_maintainer nudge for that PR with its summary, but no pings |

## 10. Later (not v1)

More event types: `ci_failed` on my PRs, `closed` (without merging),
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
3. **M3 — mini1:** systemd user unit via chezmoi and mise, encrypted credentials,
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
