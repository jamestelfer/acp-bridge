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

## Getting started

1. Install `acp-bridge` with [mise][mise] (verifies checksum and build provenance):

   ```sh
   mise use -g github:jamestelfer/acp-bridge
   ```

   See [Install acp-bridge](docs/guides/install.md) for Homebrew, Nix, the install script, manual downloads, and `go install`, and [Verify releases](docs/guides/verify-releases.md) for Sigstore attestation checks.

2. Confirm `crush --version` is `v0.105.0` or later and [configure provider credentials](docs/guides/provider-credentials.md).
3. Configure your ACP client to run `acp-bridge --shared`:
   - [Paseo](docs/guides/harnesses/paseo.md)
   - [acpx](docs/guides/harnesses/acpx.md) (headless CLI, no editor required)
   - [Zed](docs/guides/harnesses/zed.md)
   - [JetBrains IDEs](docs/guides/harnesses/jetbrains.md)
   - [Neovim](docs/guides/harnesses/neovim.md)
   - [Other ACP clients](docs/guides/harnesses/other-clients.md)

## Documentation

### Guides

- [Introduction](docs/introduction.md) — mental model, architecture diagrams, server modes, and limitations.
- [Install acp-bridge](docs/guides/install.md) — mise, install script, Homebrew, Nix, manual download, and `go install`.
- [Verify releases](docs/guides/verify-releases.md) — Sigstore build provenance, checksums, and immutable release checks.
- [Choose a server mode](docs/guides/server-modes.md) — shared, managed, and external `crush server` modes.
- [Configure provider credentials](docs/guides/provider-credentials.md) — environment forwarding, first-client-wins rules, and local host auth.
- [Share with Crush TUI](docs/guides/share-with-crush-tui.md) — live co-editing with `CRUSH_CLIENT_SERVER=1 crush`.
- [Diagnose a turn](docs/guides/diagnose-a-turn.md) — debug traces, `jq` queries, the diagnostic agent skill, and raw stdio capture.

### Reference

- [Configuration](docs/reference/configuration.md) — CLI flags, `CRUSH_ACP_*` environment variables, conflicts, exit codes, and default paths.
- [ACP support](docs/reference/acp-support.md) — supported and unsupported ACP methods, capabilities, updates, content blocks, slash commands, and questions.
- [Diagnostics](docs/reference/diagnostics.md) — JSON Lines trace schema, record kinds, operations, and fields.
- [Crush server](docs/reference/crush-server.md) — `crush server` HTTP and SSE endpoints and behaviours the bridge relies on.
- [Paseo](docs/reference/paseo.md) — verified Paseo ACP method coverage, lifecycle behaviour, rendering notes, and known issues.

### Architecture and contributing

- [Architecture](docs/architecture.md) — internal packages, event flow, locking, and reconnection.
- [Architecture decision records](docs/adr/README.md) — numbered design decisions.
- [Contributing](CONTRIBUTING.md) — toolchain setup, verification, unit/snapshot/live tests, and trace recording.

## Licence

Apache 2.0. See [LICENSE](LICENSE).

[acp]: https://agentclientprotocol.com
[crush]: https://github.com/charmbracelet/crush
[mise]: https://mise.jdx.dev/
