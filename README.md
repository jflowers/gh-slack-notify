# gh-slack-notify

Sends Slack messages about the GitHub events that matter to me: @-mentions,
comments on my issues and PRs, review approvals and change requests, and PRs
that become ready to merge. Rules can differ per org and per repo.

It runs as an always-on polling daemon (systemd on a small Linux box) and
needs nothing installed in any GitHub org.

Status: M1 (engine) and M2 (Slack delivery and the `run` loop) are done.
Deploying to mini1 is milestone M3. See [SPEC.md](SPEC.md).

## Slack setup

The bot token (`xoxb-…`) needs the `chat:write` and `im:write` scopes. Set
`slack.dm_user` to your Slack member ID (profile → ⋯ → Copy member ID), and
`/invite` the bot to any channel a rule routes to.

## Try it

```bash
go build -o gh-slack-notify ./cmd/gh-slack-notify
mkdir -p ~/.config/gh-slack-notify
cp config.example.toml ~/.config/gh-slack-notify/config.toml   # then set slack.dm_user
export SLACK_BOT_TOKEN=xoxb-...

./gh-slack-notify check                                # config, both tokens, SSO, opens the DM
./gh-slack-notify test-slack                           # a test message to your DM (or: test-slack '#channel')
./gh-slack-notify once --dry-run --backfill 24h --all  # what the last day would have sent
./gh-slack-notify explain https://github.com/OWNER/REPO/pull/N
./gh-slack-notify run                                  # the daemon; SIGHUP reloads the config
```

Locally the GitHub token falls back to `gh auth token`. On the server it uses
a classic PAT with the `repo` and `notifications` scopes, and both tokens
arrive as systemd credentials (`github-token`, `slack-token`). `--dry-run`
writes no state. Without `--backfill`, the first real run starts watching
from now.

## Delivery guarantees

New events go into an outbox in the state database in the same transaction
as the watermarks that found them, and are sent after it commits. Each
message is recorded as soon as Slack accepts it, so a crash can repeat at
most one message and a Slack outage loses nothing: queued events retry with
backoff (30 s doubling to 10 min, longer if Slack sends `Retry-After`) for up
to 24 hours. Errors that won't fix themselves, like `not_in_channel`, drop
only the route they happened on and are logged.
