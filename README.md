# gh-slack-notify

Sends Slack messages about the GitHub events that matter to me: @-mentions,
comments on my issues and PRs, review approvals and change requests, and PRs
that become ready to merge. Rules can differ per org and per repo.

It runs as an always-on polling daemon (systemd on a small Linux box) and
needs nothing installed in any GitHub org.

Status: milestone M1 (the engine) is done. Slack delivery is milestone M2. See [SPEC.md](SPEC.md).

## Try it (M1)

```bash
go build -o gh-slack-notify ./cmd/gh-slack-notify
mkdir -p ~/.config/gh-slack-notify
cp config.example.toml ~/.config/gh-slack-notify/config.toml

./gh-slack-notify check                                # config, token scopes, SSO, state path
./gh-slack-notify once --dry-run --backfill 24h --all  # what the last day would have sent
./gh-slack-notify explain https://github.com/OWNER/REPO/pull/N
```

Locally the token falls back to `gh auth token`. On the server it uses a
classic PAT with the `repo` and `notifications` scopes, passed as a systemd
credential. `--dry-run` writes no state. Without `--backfill`, the first real
run starts watching from now.
