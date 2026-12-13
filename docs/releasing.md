# Releasing

A tag `vX.Y.Z` on `main` makes a release ([release.yml](../.github/workflows/release.yml), decisions 16 and 32): the image for Docker Hub and GHCR, archives for Linux and macOS, the Homebrew formula.

```bash
git tag v0.1.0
git push origin v0.1.0
```

A **prerelease** (`v0.1.0-rc.1`) needs none of the secrets below. Without them its image is only on GHCR and the Mac binary isn't signed. It never becomes `latest`, and the Homebrew formula stays as it is. While the repository is private, so are the release and the image: use `docker login ghcr.io` with a token that has `read:packages`.

Versions only go up: every stable release becomes `latest` and the Homebrew formula, also a fix for an older version.

A run that failed can be repeated ("Re-run failed jobs"). It replaces what it has already uploaded.

## Once, before the first release

1. Settings, *Environments*: make `release`, and allow only tags `v*`. Put the secrets there:

   | Secret | |
   |---|---|
   | `DOCKERHUB_USERNAME`, `DOCKERHUB_TOKEN` | Access token with "Read & Write" for `fibre-recorder`. |
   | `MACOS_SIGN_P12`, `MACOS_SIGN_PASSWORD` | "Developer ID Application" certificate with its key, exported as `.p12`, as base64 (`base64 -i cert.p12`), and the file's password. |
   | `MACOS_NOTARY_ISSUER_ID`, `MACOS_NOTARY_KEY_ID`, `MACOS_NOTARY_KEY` | App Store Connect API key with the role Developer; the `.p8` file as base64. |
   | `HOMEBREW_TAP_KEY` | Private part of a deploy key with write access to the repository `homebrew-tap`. |

2. Settings, *Rules*: a ruleset for tags `v*`, so that only you can make, move and delete them.
3. A repository `homebrew-tap` with the same owner.

## Once, before the repository becomes public

- Choose a license and add `LICENSE`. The archives and the image then also need the notices of the Go libraries, and the image is subject to the licenses of Debian's ffmpeg (GPL).
- Replace `OWNER` in `compose.yaml`, `README.md` and `docs/guide/`, and change the Go module's name to the repository's path (decision 19), also in `Dockerfile` and `.goreleaser.yaml`.
- Turn on *Private vulnerability reporting*, which [Security](guide/security.md) mentions.
- Make the GHCR package public after the first release.

## The image's base

`Dockerfile` names the exact Debian and Go images. Update both before a release, so that it has the latest security fixes:

```bash
docker buildx imagetools inspect debian:trixie-slim --format '{{json .Manifest.Digest}}'
docker buildx imagetools inspect golang:1.27-trixie --format '{{json .Manifest.Digest}}'
```
