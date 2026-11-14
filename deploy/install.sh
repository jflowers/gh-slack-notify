#!/bin/sh
# Runs on the server as root (via sudo), from the directory `make deploy`
# copied the binary and unit into. Installs them, then (re)starts the
# service once the config and both credentials are in place.
set -eu
dir=$(dirname "$0")
etc=/etc/gh-slack-notify

install -m 0755 -o root -g root "$dir/gh-slack-notify" /usr/local/bin/gh-slack-notify
# Refuse a unit file systemd would reject (its ExecStart must exist, hence
# after the binary), before replacing the installed one.
systemd-analyze verify "$dir/gh-slack-notify.service"
install -m 0644 -o root -g root "$dir/gh-slack-notify.service" /etc/systemd/system/gh-slack-notify.service
install -d -m 0755 -o root -g root "$etc"
install -d -m 0700 -o root -g root "$etc/credentials"
if command -v restorecon >/dev/null; then
	restorecon /usr/local/bin/gh-slack-notify /etc/systemd/system/gh-slack-notify.service
fi
systemctl daemon-reload

missing=""
[ -f "$etc/config.toml" ] || missing="$missing config.toml (make push-config)"
[ -f "$etc/credentials/github-token" ] || missing="$missing github-token (make push-secrets)"
[ -f "$etc/credentials/slack-token" ] || missing="$missing slack-token (make push-secrets)"
if [ -n "$missing" ]; then
	echo "installed $(/usr/local/bin/gh-slack-notify version); not started yet, missing:$missing"
	exit 0
fi

systemctl enable --quiet gh-slack-notify
systemctl restart gh-slack-notify
sleep 3
systemctl --no-pager --lines=15 status gh-slack-notify || true
