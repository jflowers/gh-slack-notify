# gh-slack-notify

Sends Slack messages about the GitHub events that matter to me: @-mentions,
comments on my issues and PRs, review approvals and change requests, PRs
that become ready to merge, requests for my review, and my PRs merged by
someone else. Rules can differ per org and per repo. It can also post a
cheeky, emoji-laden nudge in a channel asking a maintainers' group to
approve one of my PRs once approval is all it lacks (`needs_maintainer`,
opt-in per rule), optionally with a short AI summary of the PR from an
OpenAI-compatible API (`summary = true`; see
[SPEC.md §4.3a](SPEC.md#43a-needs_maintainer)).

It runs as an always-on polling daemon (systemd on a small Linux box) and
needs nothing installed in any GitHub org.

Status: M1–M4 are done: the engine, Slack delivery, mini1 deployment, and
quiet hours (with a morning digest) and per-PR threading. See
[SPEC.md](SPEC.md).

## Slack setup

The bot token (`xoxb-…`) needs the `chat:write` and `im:write` scopes. Set
`slack.dm_user` to your Slack member ID (profile → ⋯ → Copy member ID), and
`/invite` the bot to any channel a rule routes to.

### Workspace routes (another workspace)

The bot token belongs to one workspace. To post to a channel in another,
such as a work Enterprise workspace, install a Slack app there with the
`chat:write` scope, `/invite` its bot to the channel, store its bot token
under a workspace name, and route to `<workspace>:#channel` (or
`<workspace>:<channel ID>`):

```bash
# A secret: Keychain, not the config file.
security add-generic-password -U -s gh-slack-notify -a slack-token-work -w
./gh-slack-notify test-slack work:#forum-fullsend-ai
```

On a server, use the systemd credential `slack-token-<workspace>` or
`$SLACK_BOT_TOKEN_<WORKSPACE>` (`SLACK_BOT_TOKEN_WORK`). These posts thread
like any other, and a maintainers' nudge is struck through once its PR is
merged or closed (an incoming webhook's posts can't be edited).

### Webhook routes (another workspace)

If you can't get a bot token in the other workspace, add an incoming webhook
to an app there (Slack app settings → Incoming Webhooks → Add New Webhook →
pick the channel) and route to `webhook:<name>`:

```bash
# The URL is a secret: Keychain, not the config file.
security add-generic-password -U -s gh-slack-notify -a webhook-fullsend -w
./gh-slack-notify test-slack webhook:fullsend
```

On a server, use the systemd credential `webhook-<name>` or
`$SLACK_WEBHOOK_<NAME>` (`SLACK_WEBHOOK_FULLSEND`). Each webhook is tied to
the one channel picked when it was made. Webhook posts can't be threaded,
so `thread_by_item` doesn't apply to them, and nudges sent through one
aren't struck through when the PR merges. Only
`https://hooks.slack.com/` URLs are accepted. Your DMs, digests and health
alerts keep using the bot token.

## Try it

```bash
go build -o gh-slack-notify ./cmd/gh-slack-notify
mkdir -p ~/.config/gh-slack-notify
cp config.example.toml ~/.config/gh-slack-notify/config.toml   # then set slack.dm_user

# Store the bot token in the macOS Keychain. With -w last, `security`
# prompts for it, so it never lands in shell history.
security add-generic-password -U -s gh-slack-notify -a slack-token -w

./gh-slack-notify check                                # config, both tokens, SSO, opens the DM
./gh-slack-notify test-slack                           # a test message to your DM (or: test-slack '#channel')
./gh-slack-notify once --dry-run --backfill 24h --all  # what the last day would have sent
./gh-slack-notify explain https://github.com/OWNER/REPO/pull/N
./gh-slack-notify summarize https://github.com/OWNER/REPO/pull/N  # the AI summary a nudge would carry
./gh-slack-notify nudge --status https://github.com/OWNER/REPO/pull/N  # when it last nudged the maintainers
./gh-slack-notify nudge https://github.com/OWNER/REPO/pull/N     # have the running daemon nudge them now
./gh-slack-notify run                                  # the daemon; SIGHUP reloads the config
```

### Where tokens come from

Each token is looked up in this order, first match wins:

| | GitHub | Slack |
|---|---|---|
| 1. flag | `--github-token-file` | `--slack-token-file` |
| 2. systemd credential (server) | `$CREDENTIALS_DIRECTORY/github-token` | `$CREDENTIALS_DIRECTORY/slack-token` |
| 3. environment | `$GITHUB_TOKEN` | `$SLACK_BOT_TOKEN` |
| 4. macOS Keychain | service `gh-slack-notify`, account `github-token` | service `gh-slack-notify`, account `slack-token` |
| 5. dev fallback | `gh auth token` | none |

On the Mac, use the Keychain. On the server (mini1), both tokens are root-only
files passed in as systemd credentials, so nothing else on the box can read
them. The server's GitHub token is a classic PAT with the `repo` and
`notifications` scopes. `check` prints where each token came from.

`--dry-run` writes no state. Without `--backfill`, the first real run starts
watching from now.

## Delivery guarantees

New events go into an outbox in the state database in the same transaction
as the watermarks that found them, and are sent after it commits. Each
message is recorded as soon as Slack accepts it, so a crash can repeat at
most one message and a Slack outage loses nothing: queued events retry with
backoff (30 s doubling to 10 min, longer if Slack sends `Retry-After`) for up
to 24 hours. Errors that won't fix themselves, like `not_in_channel`, drop
only the route they happened on and are logged.

## Deploy to mini1

mini1 runs it as a systemd user service managed by the dotfiles repo, like
herdr: mise installs the binary from a version tag, and chezmoi installs the
unit, the config and the tokens. See [SPEC.md §8](SPEC.md#8-operations-mini1)
for the pieces. Day to day:

- **Release:** tag `vX.Y.Z` here, then bump
  `"go:github.com/jflowers/gh-slack-notify/cmd/gh-slack-notify"` in the
  dotfiles' `dot_config/mise/config.toml`.
- **Config:** edit `dot_config/gh-slack-notify/config.toml` in the dotfiles.
- **Tokens:** `secrets/encrypt.sh edit gh-slack-notify` in the dotfiles. The
  GitHub one is a classic PAT with `repo` and `notifications`.
- **Logs:** `ssh mini1 journalctl --user -u gh-slack-notify -f`

Commit, and the fleet rollout applies it. Don't also run `gh-slack-notify run`
on a Mac once mini1 is live, or you'll get every message twice.
