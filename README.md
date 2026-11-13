# gh-slack-notify

Sends Slack messages about the GitHub events that matter to me: @-mentions,
comments on my issues and PRs, review approvals and change requests, and PRs
that become ready to merge. Rules can differ per org and per repo.

It runs as an always-on polling daemon (systemd on a small Linux box) and
needs nothing installed in any GitHub org.

Status: design. See [SPEC.md](SPEC.md).
