# Install acp-bridge

This guide installs the `acp-bridge` binary on Linux, macOS, or Windows (`amd64` and `arm64`).

Pre-built binaries are published to [GitHub Releases][releases]. Every release archive and the install script carry a Sigstore build provenance attestation; see [Verify releases](verify-releases.md).

## Prerequisites

- Crush `v0.105.0` or later installed (confirm with `crush --version`).

## mise

[mise][mise] installs from GitHub Releases and verifies the artifact's checksum and build provenance attestation automatically.

1. Install `acp-bridge` globally:

   ```sh
   mise use -g github:jamestelfer/acp-bridge
   ```

2. Confirm the binary is on your `PATH`:

   ```sh
   acp-bridge --version
   ```

## Install script

Each release includes an installer that detects your platform and checks the download against embedded checksums.

1. Download and run the latest installer:

   ```sh
   curl -fsSL https://github.com/jamestelfer/acp-bridge/releases/latest/download/install.sh | sh
   ```

   The script installs to `~/.local/bin`. Pass `-b <dir>` for another directory.

   To pin a specific version, fetch the script from that release so its embedded checksums match:

   ```sh
   curl -fsSL https://github.com/jamestelfer/acp-bridge/releases/download/v1.2.3/install.sh \
     | sh -s -- -b /usr/local/bin v1.2.3
   ```

   To verify the installer's provenance attestation before running it (which covers the binary through the embedded checksums):

   ```sh
   curl -fsSL -O https://github.com/jamestelfer/acp-bridge/releases/latest/download/install.sh
   gh attestation verify install.sh --repo jamestelfer/acp-bridge \
     --signer-workflow chinmina/.github/.github/workflows/goreleaser-release.yml
   sh install.sh
   ```

2. Confirm the installed version:

   ```sh
   acp-bridge --version
   ```

## Homebrew

1. Install from the Homebrew tap:

   ```sh
   brew install jamestelfer/tap/acp-bridge
   ```

2. Confirm the installed version:

   ```sh
   acp-bridge --version
   ```

## Nix

1. Install into your Nix profile:

   ```sh
   nix profile install github:jamestelfer/nixpkgs#acp-bridge
   ```

2. Confirm the installed version:

   ```sh
   acp-bridge --version
   ```

## Manual download

1. Download the archive for your platform, verify its provenance, and install it on your `PATH`:

   ```sh
   OS=linux ARCH=amd64   # or darwin/windows, arm64
   curl -fsSLO "https://github.com/jamestelfer/acp-bridge/releases/latest/download/acp-bridge_${OS}_${ARCH}.tar.gz"
   gh attestation verify "acp-bridge_${OS}_${ARCH}.tar.gz" --repo jamestelfer/acp-bridge \
     --signer-workflow chinmina/.github/.github/workflows/goreleaser-release.yml
   tar -xzf "acp-bridge_${OS}_${ARCH}.tar.gz" acp-bridge
   install -m 0755 acp-bridge ~/.local/bin/
   ```

   Windows archives use `.zip`.

2. Confirm the installed version:

   ```sh
   acp-bridge --version
   ```

## `go install`

Building from source requires Go 1.27 or later. Source builds report the module version (such as `v0.4.0`) instead of release build metadata.

1. Install the latest tagged release:

   ```sh
   go install github.com/jamestelfer/acp-bridge/cmd/acp-bridge@latest
   ```

2. Confirm the installed version:

   ```sh
   acp-bridge --version
   ```

[releases]: https://github.com/jamestelfer/acp-bridge/releases
[mise]: https://mise.jdx.dev/
