# Releasing

A tag `vX.Y.Z` on `main` makes a release ([release.yml](../.github/workflows/release.yml), decisions 16 and 32): the image for Docker Hub and GHCR, archives for Linux and macOS, the Homebrew formula.

```bash
git tag v0.1.0
git push origin v0.1.0
```

A **prerelease** (`v0.1.0-rc.1`) needs none of the secrets below. Its image is only on GHCR, and the Mac binary is signed only if all the secrets for it are there. It never becomes `latest`, and the Homebrew formula stays as it is. While the repository is private, so are the release and the image. To try it:

```bash
gh release download v0.1.0-rc.1 --pattern compose.yaml   # names this version
docker login ghcr.io                                     # your GitHub name, and a token with read:packages
```

Only the highest version becomes `latest` and the Homebrew formula. A fix for an older one gets an image with its exact version, and its archives.

The release builds only what it needs (decision 40). It doesn't run the tests again when `ci` passed on `main` for the tagged commit; if that run is still going, it waits for it, so a tag right after a merge is fine. Without a run that passed, it runs `ci` itself. Meanwhile, each processor's image is built on a machine with that processor; after the tests, they are joined into one image with the release's tags.

A run that failed can be repeated ("Re-run failed jobs"). It replaces what it has already uploaded.

## Once: pulling from Docker Hub as a user

The image builds in CI and the release pull BuildKit, Go and Alpine from Docker Hub (CI's test container is pulled before any step, anonymously; GitHub's runners are exempt from the limit). Anonymously, that counts against the GitHub runner's address, which many share: Docker Hub limits it, and now and then blocks it for a while ("too many failed login attempts"). So both log in first, if these two **repository** secrets are there (Settings, *Secrets and variables*, *Actions*), and pull anonymously if not:

| Secret | |
|---|---|
| `DOCKERHUB_USERNAME` | The Docker Hub account. |
| `DOCKERHUB_READ_TOKEN` | A personal access token of that account with "Public Repo Read-only". |

```bash
gh secret set DOCKERHUB_USERNAME
gh secret set DOCKERHUB_READ_TOKEN   # asks for the token; it isn't echoed
```

Pull requests from forks get no secrets, and pull anonymously. A stable release logs in with `DOCKERHUB_TOKEN` instead, a prerelease with the read-only token. If the `release` environment has a `DOCKERHUB_USERNAME` of its own, it is the name there too, so it must be the same account as the read-only token.

## Once, before the first release

In this order, so that nobody else can start a release once the secrets are there. Rules and environments need GitHub Pro while the repository is private.

1. Settings, *Rules*: a ruleset for tags `v*`, so that only you can make, move and delete them ("Release tags", bypass: Admin). And a second one without anyone to bypass it, so that not even you can move or delete a published tag ("Published release tags stay": update, deletion, non-fast-forward). To repair a tag that went wrong, turn the second one off for that, and on again.
2. A repository `homebrew-fibre-recorder` with the same owner (the tap `OWNER/fibre-recorder`, after the convention `homebrew-<name>`), and with a README: an empty one can't be checked out.
3. Settings, *Environments*: make `release`, and allow only tags `v*`. Put the secrets there:

   | Secret | |
   |---|---|
   | `DOCKERHUB_USERNAME`, `DOCKERHUB_TOKEN` | Access token with "Read & Write" for `fibre-recorder`. |
   | `MACOS_SIGN_P12`, `MACOS_SIGN_PASSWORD` | "Developer ID Application" certificate with its key, exported as `.p12`, as base64 (`base64 -i cert.p12`), and the file's password. |
   | `MACOS_NOTARY_ISSUER_ID`, `MACOS_NOTARY_KEY_ID`, `MACOS_NOTARY_KEY` | App Store Connect API key with the role Developer; the `.p8` file as base64. |
   | `HOMEBREW_TAP_KEY` | Private part of a deploy key with write access to the repository `homebrew-fibre-recorder`. |

## Once, before the repository becomes public

- Done (16 December 2026): `OWNER` is `ralph` in `compose.yaml`, `docs/guide/` and `packaging/docker/`, and `ralph/homebrew-fibre-recorder` exists.
- Done (19 December 2026, decision 52): `LICENSE` is Apache 2.0. The archives and the image carry it with `THIRD_PARTY_NOTICES`, the licenses of Go and the Go libraries; after a change to `go.mod`, run `packaging/notices.sh > THIRD_PARTY_NOTICES` (CI checks it). The Go module is `github.com/ralph/fibre-recorder` (decision 19).
- Turn on *Private vulnerability reporting*, which [Security](guide/security.md) mentions.
- Done (19 December 2026): the GHCR package is public, since `v0.1.0`.

## The image's base

`Dockerfile` names the base images by tag, without a digest (decisions 43, 54): `alpine:3.25` and `golang:1.27-alpine3.25`. Every release build pulls their current state, with the latest security fixes. Before a release, check which ffmpeg the image gets (the recorder needs 9.1 or later):

```bash
docker run --rm alpine:3.25 sh -c 'apk update -q >/dev/null && apk policy ffmpeg | sed -n 2p'
```

On each Alpine release (decision 54 c), move the base image, the build stage and CI's test container to it together, and check the ffmpeg it brings. CI fails while they differ.
