# Run all checks before committing
verify: fmt build lint test

# Format all Go source files
fmt:
    gofmt -w .

# Run all tests
test *args:
    go test ./... {{args}}

# Regenerate go-snaps golden files; always review and commit the diff
snapshots *args:
    UPDATE_SNAPS=true go test ./... {{args}}

# Build the binary as an unreleased build: the version in version.txt plus +dev.<short commit>
build *args:
    #!/usr/bin/env bash
    set -euo pipefail
    mkdir -p dist
    commit="$(git rev-parse --short HEAD 2>/dev/null || true)"
    version="$(tr -d '[:space:]' < version.txt)+dev${commit:+.${commit}}"
    date="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    env CGO_ENABLED=0 go build -trimpath \
        -ldflags "-X main.version=${version} -X main.commit=${commit} -X main.date=${date}" \
        -o dist/acp-bridge {{args}} ./cmd/acp-bridge

# Run linter, including the files that build only with the live tag
lint:
    golangci-lint run --build-tags live ./...

# Cross-platform snapshot build for every release matrix target (via goreleaser)
xbuild *args:
    goreleaser build --snapshot --clean {{args}}

# Drive the built binary against a running crush server (needs CRUSH_ACP_URL and LIVE_CWD; TestSmoke starts its own server when CRUSH_ACP_URL is unset)
live *args: build
    go test -tags live -count=1 -timeout 120m -v ./internal/live/ {{args}}

acpx_version := "0.22.0"

# Send one prompt through the built bridge with acpx (needs a running crush server and LIVE_CWD)
acpx prompt: build
    #!/usr/bin/env bash
    set -euo pipefail
    url="${CRUSH_ACP_URL:-http://127.0.0.1:8484}"
    npx -y "acpx@{{acpx_version}}" \
        --cwd "${LIVE_CWD:?set LIVE_CWD to the project directory}" \
        --agent "$PWD/dist/acp-bridge --crush-url ${url}" \
        --approve-all exec {{quote(prompt)}}

# Record a Crush SSE trace into testdata/ (needs a running crush server and a configured provider)
[positional-arguments]
record-trace name action +prompts:
    #!/usr/bin/env bash
    set -euo pipefail
    url="${CRUSH_ACP_URL:-http://127.0.0.1:8484}"
    name="$1" action="$2"
    shift 2
    scripts/record-trace "${url}" "${LIVE_CWD:?set LIVE_CWD to the project directory}" \
        "testdata/${name}.sse" "${action}" "$@"
