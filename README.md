# gh-slack-notify

Sends Slack messages about the GitHub events that matter to me: @-mentions,
comments on my issues and PRs, review approvals and change requests, and PRs
that become ready to merge. Rules can differ per org and per repo.

It runs as an always-on polling daemon (systemd on a small Linux box) and
needs nothing installed in any GitHub org.

Status: M1–M3 are done (engine, Slack delivery, mini1 deployment). Quiet
hours and threading are M4. See [SPEC.md](SPEC.md).

## Slack setup

The bot token (`xoxb-…`) needs the `chat:write` and `im:write` scopes. Set
`slack.dm_user` to your Slack member ID (profile → ⋯ → Copy member ID), and
`/invite` the bot to any channel a rule routes to.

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

One-time setup on the Mac:

1. Make a **classic** GitHub PAT with the `repo` and `notifications` scopes
   (fine-grained tokens can't read notifications), authorize it for any SSO
   orgs, and store it: `security add-generic-password -U -s gh-slack-notify -a github-token -w`
   (local runs will then use it too, instead of `gh auth token`).
2. Make a healthchecks.io check (period 2 min, grace 5 min), connect its Slack
   integration, and put its ping URL in `health.heartbeat_url`.
3. `ssh mini1 true` once to accept mini1's host key.

Then (each step asks for your sudo password on mini1):

```bash
make deploy         # binary + systemd unit; installs, doesn't start yet
make push-config    # validates and installs your config
make push-secrets   # both tokens from the Keychain → root-only files
make deploy         # now starts it, and shows its status
make logs           # follow it
```

Later, `make deploy` ships a new build and `make push-config` a config
change (reloaded without a restart).
