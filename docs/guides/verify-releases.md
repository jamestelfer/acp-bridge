# Verify releases

This guide verifies the integrity and provenance of downloaded `acp-bridge` release artifacts.

Release archives and `install.sh` carry a [build provenance attestation][github-attestations] created with [Sigstore][sigstore] keyless signing. Each artifact is bound by digest to the source commit and workflow run that built it, with no long-lived signing key.

## Prerequisites

- A downloaded `acp-bridge` release archive, `install.sh`, or `checksums.txt` from [GitHub Releases][releases].
- [GitHub CLI][gh-cli] `2.49.0` or later for provenance attestations, or `2.81.0` or later for immutable release checks.

## Build provenance attestation

1. Verify a downloaded archive or `install.sh` against the repository and release workflow:

   ```sh
   gh attestation verify acp-bridge_linux_amd64.tar.gz --repo jamestelfer/acp-bridge \
     --signer-workflow chinmina/.github/.github/workflows/goreleaser-release.yml
   ```

   `--repo` checks the source repository. `--signer-workflow` is required because artifacts are signed by the shared release workflow in `chinmina/.github` rather than a workflow in this repository.

   `gh attestation verify` exits with code `0` and prints the matched predicate and workflow run.

## Checksums

1. Download `checksums.txt` alongside your release archive from the same release tag.
2. Check the SHA-256 digest:

   ```sh
   # Linux
   sha256sum --check --ignore-missing checksums.txt

   # macOS
   shasum -a 256 --check --ignore-missing checksums.txt
   ```

   The command prints `<archive>: OK` when the digest matches.

## Immutable release attestation

Releases are immutable: once published, their assets cannot be changed and their tag cannot be moved. GitHub records a release attestation binding the tag, commit, and every asset.

1. Verify a downloaded file against its release tag (requires GitHub CLI `2.81.0` or later):

   ```sh
   gh release verify-asset v1.2.3 acp-bridge_linux_amd64.tar.gz --repo jamestelfer/acp-bridge
   ```

   The command confirms the asset digest matches the immutable release record.

[github-attestations]: https://docs.github.com/en/actions/security-for-github-actions/using-artifact-attestations/using-artifact-attestations-to-establish-provenance-for-builds
[sigstore]: https://www.sigstore.dev/
[releases]: https://github.com/jamestelfer/acp-bridge/releases
[gh-cli]: https://cli.github.com/
