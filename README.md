<h1>
  <picture>
    <source srcset="docs/assets/header@2x.jpg 2x, docs/assets/header.jpg 1x" type="image/jpeg">
    <img src="docs/assets/header.jpg" srcset="docs/assets/header.jpg 1x, docs/assets/header@2x.jpg 2x" alt="ACP Bridge" width="800">
  </picture>
</h1>

> [!NOTE]
> **Early release.** `acp-bridge` is in regular use for daily development and
> tested across a wide set of models, though rough edges with specific ACP
> clients and providers may still turn up.

An [Agent Client Protocol][acp] (ACP) bridge for [Crush][crush]. `acp-bridge` speaks ACP over stdio and relays sessions to a running `crush server`, so an ACP editor and the Crush TUI work inside the same live sessions.

Requires Crush `v0.105.0` or later; the bridge refuses older servers when opening a session.

## Contents

- [Getting started](#getting-started)
- [Installation](#installation)
- [Verifying releases](#verifying-releases)
- [Documentation](#documentation)
  - [Introduction](docs/introduction.md)
  - [ACP client guides](#acp-client-guides)
  - [Operational guides](#operational-guides)
  - [Reference](#reference)
  - [Architecture and contributing](#architecture-and-contributing)
- [Licence](#licence)

## Getting started

1. [Install](#installation) and [verify](#verifying-releases) `acp-bridge`, and confirm `crush --version` is `v0.105.0` or later.
2. [Configure provider credentials](docs/guides/provider-credentials.md) for your model providers.
3. Configure your ACP client to run `acp-bridge --shared`:
   - [Paseo](docs/guides/harnesses/paseo.md)
   - [acpx](docs/guides/harnesses/acpx.md) (headless CLI, no editor required)
   - [Zed](docs/guides/harnesses/zed.md)
   - [JetBrains IDEs](docs/guides/harnesses/jetbrains.md)
   - [Neovim](docs/guides/harnesses/neovim.md)
   - [Other ACP clients](docs/guides/harnesses/other-clients.md)

Read the [Introduction](docs/introduction.md) for a high-level overview of how `acp-bridge`, `crush server`, and ACP clients fit together.

## Installation

Pre-built binaries for Linux, macOS, and Windows (amd64 and arm64) are published to
[GitHub Releases](https://github.com/jamestelfer/acp-bridge/releases). Every artifact
carries a build provenance attestation; see [Verifying releases](#verifying-releases).

<details>
<summary><strong>mise (recommended)</strong></summary>

[mise](https://mise.jdx.dev/) installs from GitHub Releases and verifies the
artifact's checksum and build provenance attestation:

```sh
mise use -g github:jamestelfer/acp-bridge
```

</details>

<details>
<summary><strong>Install script</strong></summary>

Each release includes an installer that detects your platform and checks the
download against the checksums embedded in the script:

```sh
curl -fsSL https://github.com/jamestelfer/acp-bridge/releases/latest/download/install.sh | sh
```

It installs to `~/.local/bin`. Pass `-b` for another directory. To pin a
version, fetch the script from that release, so its embedded checksums match:

```sh
curl -fsSL https://github.com/jamestelfer/acp-bridge/releases/download/v1.2.3/install.sh \
  | sh -s -- -b /usr/local/bin v1.2.3
```

The script has its own attestation. A verified script holds the genuine checksums
for its release and enforces them on the binary, so verifying the script covers
the binary for that release:

```sh
curl -fsSL -O https://github.com/jamestelfer/acp-bridge/releases/latest/download/install.sh
gh attestation verify install.sh --repo jamestelfer/acp-bridge \
  --signer-workflow chinmina/.github/.github/workflows/goreleaser-release.yml
sh install.sh
```

</details>

<details>
<summary><strong>Homebrew</strong></summary>

```sh
brew install jamestelfer/tap/acp-bridge
```

</details>

<details>
<summary><strong>Nix</strong></summary>

```sh
nix profile install github:jamestelfer/nixpkgs#acp-bridge
```

</details>

<details>
<summary><strong>Manual download</strong></summary>

Download the archive for your platform, verify its provenance, and put the binary on your `PATH`:

```sh
OS=linux ARCH=amd64   # or darwin/windows, arm64
curl -fsSLO "https://github.com/jamestelfer/acp-bridge/releases/latest/download/acp-bridge_${OS}_${ARCH}.tar.gz"
gh attestation verify "acp-bridge_${OS}_${ARCH}.tar.gz" --repo jamestelfer/acp-bridge \
  --signer-workflow chinmina/.github/.github/workflows/goreleaser-release.yml
tar -xzf "acp-bridge_${OS}_${ARCH}.tar.gz" acp-bridge
install -m 0755 acp-bridge ~/.local/bin/
```

Windows archives are `.zip`.

</details>

<details>
<summary><strong>go install</strong></summary>

Builds from source report the module version, such as `v0.1.0`, instead of the
release build metadata.

```sh
go install github.com/jamestelfer/acp-bridge/cmd/acp-bridge@latest
```

</details>

## Verifying releases

Release archives and `install.sh` carry a
[build provenance attestation](https://docs.github.com/en/actions/security-for-github-actions/using-artifact-attestations/using-artifact-attestations-to-establish-provenance-for-builds)
created with [Sigstore](https://www.sigstore.dev/) keyless signing. Each artifact
is bound, by digest, to the source commit and the workflow run that built it.
No long-lived signing key exists.

Verify a downloaded artifact with the [GitHub CLI](https://cli.github.com/) (2.49.0 or later):

```sh
gh attestation verify acp-bridge_linux_amd64.tar.gz --repo jamestelfer/acp-bridge \
  --signer-workflow chinmina/.github/.github/workflows/goreleaser-release.yml
```

`--repo` checks the source repository. `--signer-workflow` is required because
the artifacts are signed by the shared release workflow in `chinmina/.github`,
not by a workflow in this repository.

`checksums.txt` lists every archive. After downloading it alongside an archive, check with
`sha256sum --check --ignore-missing checksums.txt`, or `shasum -a 256 --check --ignore-missing checksums.txt` on macOS.

Releases are immutable: once published, their assets cannot be changed and
their tag cannot be moved. GitHub records a release attestation of the tag,
commit, and every asset. Check a downloaded file against it with GitHub CLI
2.81.0 or later:

```sh
gh release verify-asset v1.2.3 acp-bridge_linux_amd64.tar.gz --repo jamestelfer/acp-bridge
```

## Documentation

### Overview

- [Introduction](docs/introduction.md) — mental model, architecture diagrams, server modes, and limitations.

### ACP client guides

- [Paseo](docs/guides/harnesses/paseo.md) — shared-server provider setup, model refresh, and rendering notes.
- [acpx](docs/guides/harnesses/acpx.md) — headless CLI usage for scripts and quick verification.
- [Zed](docs/guides/harnesses/zed.md) — custom External Agent configuration.
- [JetBrains IDEs](docs/guides/harnesses/jetbrains.md) — custom agent setup in `~/.jetbrains/acp.json`.
- [Neovim](docs/guides/harnesses/neovim.md) — CodeCompanion.nvim and avante.nvim setups.
- [Other ACP clients](docs/guides/harnesses/other-clients.md) — generic `command`/`args`/`env` stdio pattern.

### Operational guides

- [Choose a server mode](docs/guides/server-modes.md) — shared, managed, and external `crush server` modes.
- [Configure provider credentials](docs/guides/provider-credentials.md) — environment forwarding, first-client-wins rules, and local host auth.
- [Share sessions with Crush TUI](docs/guides/share-with-crush-tui.md) — live co-editing with `CRUSH_CLIENT_SERVER=1 crush`.
- [Diagnose a turn](docs/guides/diagnose-a-turn.md) — debug traces, `jq` queries, the diagnostic agent skill, and raw stdio capture.

### Reference

- [Configuration](docs/reference/configuration.md) — CLI flags, `CRUSH_ACP_*` environment variables, conflicts, exit codes, and default paths.
- [ACP support](docs/reference/acp-support.md) — supported and unsupported ACP methods, capabilities, updates, content blocks, and questions.
- [Diagnostics](docs/reference/diagnostics.md) — JSON Lines trace schema, record kinds, operations, and fields.
- [Crush server reference](docs/reference/crush-server.md) — `crush server` HTTP/SSE endpoints and behaviours the bridge relies on.

### Architecture and contributing

- [Architecture](docs/architecture.md) — internal packages, event flow, locking, and reconnection.
- [Architecture decision records](docs/adr/README.md) — numbered design decisions.
- [Contributing](CONTRIBUTING.md) — toolchain setup, verification, unit/snapshot/live tests, and trace recording.

## Licence

Apache 2.0. See [LICENSE](LICENSE).

[acp]: https://agentclientprotocol.com
[crush]: https://github.com/charmbracelet/crush
