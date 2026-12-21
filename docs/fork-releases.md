# Fork releases and self-update

`.github/workflows/fork-release.yml` mirrors published official releases into
this fork without rewriting the fork's commits.

## What a run does

Every 15 minutes, or when dispatched manually, the workflow reads the official
update feed (`usemagpie.ai/api/latest`) and its published-release notes. It
ignores upstream tags whose official release is unpublished.

For official version `X.Y.Z`, it:

1. Checks whether `vX.Y.Z-jdfcc.1` is already published here. A published
   release is the version record, so the run stops before merging or building.
2. Fetches upstream tag `vX.Y.Z` from `yetone/magpie` and merges it into this
   fork's default branch with a merge commit. A conflict fails the run without
   publishing anything.
3. Builds the Windows amd64 desktop app and CLI with version
   `X.Y.Z-jdfcc.1`.
4. Writes `SHA256SUMS`, signs it with the fork's Ed25519 key, attests both
   executables with GitHub build provenance, and writes `latest.json` and
   `notes.json`.
5. Pushes the merge to the default branch, then publishes the GitHub release
   at `vX.Y.Z-jdfcc.1` and marks it Latest when it is the highest fork version.

The workflow group `fork-upstream-release` serializes runs. A draft or a tag
without a published release is replaced on the next attempt; only a published
release stops rebuilding that version.

The client's update feed is:

`https://github.com/jdfcc/magpie-lw/releases/latest/download/latest.json`

The same URL shape serves `notes.json`. Assets download from the
version-specific fork release, whose SHA-256 values are the ones covered by
the signed `SHA256SUMS`. The client also verifies the binaries' GitHub build
attestation against this repository and `.github/workflows/fork-release.yml`
on `main`.

## Repository settings

The workflow reads:

- secret `FORK_UPDATE_SIGNING_KEY`: PEM-encoded Ed25519 private key;
- variable `FORK_UPDATE_SIGNING_PUBLIC_KEY`: base64 of its raw 32-byte public
  key, the same value embedded into fork builds;
- optional variables `FORK_UPSTREAM_REPO` (default `yetone/magpie`),
  `FORK_OFFICIAL_FEED` (default `https://usemagpie.ai/api/latest`),
  `FORK_OFFICIAL_NOTES` (default `https://usemagpie.ai/api/notes`), and
  `FORK_RELEASE_SUFFIX` (default `jdfcc.1`).

The public key is not a request credential. It only verifies the signed
checksums, matching the official updater's existing trust model.

## Building locally with the fork feed

`make` accepts the same update settings as link-time variables. For example:

```sh
make build-release VERSION=0.1.7028-jdfcc.1 \
  UPDATE_FEED=https://github.com/jdfcc/magpie-lw/releases/latest/download/latest.json \
  UPDATE_NOTES_FEED=https://github.com/jdfcc/magpie-lw/releases/latest/download/notes.json \
  UPDATE_RELEASE_REPO=jdfcc/magpie-lw \
  UPDATE_SIGNING_PUBLIC_KEY="$FORK_UPDATE_SIGNING_PUBLIC_KEY" \
  UPDATE_ATTEST_REPO=jdfcc/magpie-lw \
  UPDATE_ATTEST_WORKFLOW=fork-release.yml
```

Without those variables, builds keep the official endpoint, repository,
signing key, and attestation identity.

## Bootstrap

A binary built before these settings were embedded still trusts only the
official update feed. Install one fork release compiled with the fork feed
once. It is a normal release version (`X.Y.Z-jdfcc.1`), so subsequent runs of
this workflow appear in Settings as available updates and replace it in
place. The app's configured check interval still applies; `magpie update
check` checks immediately.
