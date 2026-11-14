# Deploy to the services box. Targets that touch HOST ask for your sudo
# password there (ssh -t), since jflowers needs one on fleet machines.
HOST    ?= mini1
CONFIG  ?= $(HOME)/.config/gh-slack-notify/config.toml
BIN     := gh-slack-notify
VERSION := $(shell git describe --always --dirty 2>/dev/null || echo dev)
LINUX   := dist/$(BIN)-linux-amd64
KEYCHAIN_SERVICE := gh-slack-notify

.PHONY: build test linux deploy push-config push-secrets status logs

build:
	go build -ldflags "-X main.version=$(VERSION)" -o $(BIN) ./cmd/$(BIN)

test:
	go vet ./... && go test -race ./...

# Static, cgo-free binary for the server (linux/amd64).
linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
		-ldflags "-s -w -X main.version=$(VERSION)" -o $(LINUX) ./cmd/$(BIN)

# Copy the binary and unit over, install them, and restart the service.
deploy: linux
	ssh $(HOST) 'rm -rf /tmp/gh-slack-notify-deploy && mkdir -m 0700 /tmp/gh-slack-notify-deploy'
	scp -q $(LINUX) $(HOST):/tmp/gh-slack-notify-deploy/$(BIN)
	scp -q deploy/$(BIN).service deploy/install.sh $(HOST):/tmp/gh-slack-notify-deploy/
	ssh -t $(HOST) 'sudo sh /tmp/gh-slack-notify-deploy/install.sh; rm -rf /tmp/gh-slack-notify-deploy'

# Validate the local config, copy it over, and reload the running service.
push-config:
	go run ./cmd/$(BIN) --config $(CONFIG) validate
	scp -q $(CONFIG) $(HOST):/tmp/gh-slack-notify-config.toml
	ssh -t $(HOST) 'sudo install -D -m 0644 -o root -g root /tmp/gh-slack-notify-config.toml /etc/gh-slack-notify/config.toml \
		&& rm -f /tmp/gh-slack-notify-config.toml \
		&& { ! systemctl is-active --quiet $(BIN) || sudo systemctl reload $(BIN); } && echo "config installed"'

# Copy both tokens from this Mac's Keychain into root-only files on HOST.
# Each passes through a 0600 file in /dev/shm (RAM) between the copy and the
# sudo install; it never touches a disk, a command line, or shell history.
push-secrets:
	@cmd=""; \
	for name in github-token slack-token; do \
		tok=$$(security find-generic-password -s $(KEYCHAIN_SERVICE) -a $$name -w 2>/dev/null) || { \
			echo "no $$name in the Keychain; store it with:"; \
			echo "  security add-generic-password -U -s $(KEYCHAIN_SERVICE) -a $$name -w"; exit 1; }; \
		f=$$(printf '%s' "$$tok" | ssh $(HOST) 'umask 077; f=$$(mktemp /dev/shm/gsn.XXXXXX) && cat > $$f && echo $$f') || exit 1; \
		cmd="$$cmd install -D -m 0600 -o root -g root $$f /etc/gh-slack-notify/credentials/$$name && rm -f $$f &&"; \
	done; \
	ssh -t $(HOST) "sudo sh -c '$$cmd { ! systemctl is-active --quiet $(BIN) || systemctl restart $(BIN); }' && echo 'tokens installed'"

status:
	ssh $(HOST) 'systemctl --no-pager status $(BIN)'

logs:
	ssh -t $(HOST) 'journalctl -u $(BIN) -f -o cat'
