# Contributing

## Pin every toolchain, tool and image to one exact release

Every toolchain, tool and image this repo is built, tested or developed with
is pinned to one exact release, so the same commit always builds and tests
with the same software. Nothing floats: no `@latest`, no `:latest`, no
floating image tag (such as a major-only or minor-only tag), and no version
range.

Each pin has one owner file. This document names the owners and copies none
of their versions, tags or digests, so it never goes stale; read the current
value in the owning file.

| What | Owner | Form |
|---|---|---|
| Go | `go.mod`, its `toolchain` line | `toolchain goX.Y.Z`, a full patch release |
| Dev tools (e.g. Air) | `go.mod` `tool` and `require` lines, hashes in `go.sum` | an exact `vX.Y.Z`, run with `go tool <name>` |
| Go build/test image | `Dockerfile`, its `FROM` line | an exact tag plus `@sha256:<digest>` |
| Postgres test image | `compose.yaml`, the `test-pg` service's `image:` | an exact tag plus `@sha256:<digest>` |

How the pins are used:

- **Go.** The `Makefile` reads the release from `go.mod`'s `toolchain` line
  and runs every `go` command under exactly that release (Go downloads it if
  your installed Go differs). `make` stops with an error if the line is
  missing. Never hard-code the release anywhere else.
- **Tools.** Dev tools are locked as `go.mod` tools and run with
  `go tool <name>` (e.g. `make dev` runs `go tool air`). Never install a tool
  with `go install ...@latest`, and never rely on whatever is on your `PATH`.
- **Images.** The `Dockerfile` image's Go release must equal `go.mod`'s
  `toolchain` release; the image sets `GOTOOLCHAIN=local` and its build fails
  if the two differ. The Postgres image used by the integration tests is
  named only in `compose.yaml` (`docker compose up -d test-pg`); docs and
  test comments point at the service rather than repeating the image.

## Bumping a pin

Bump a pin only in its owner file, then run the pin tests:

```sh
go test ./internal/pins/
```

The pin tests run the real `Makefile`, so they need GNU `make` and `awk` on
your host besides Go; without `make` they fail rather than skip. On a host
without them, run the tests in the pinned image instead, which has both:

```sh
docker build -t munchbot-dev . && docker run --rm munchbot-dev go test ./internal/pins/
```

- **Go:** edit the `toolchain` line in `go.mod`, then update the
  `Dockerfile`'s `FROM` to the image for the same release and refresh its
  `@sha256:` digest from the registry.
- **A tool:** run `go get -tool <module>@vX.Y.Z` (it updates `go.mod` and
  `go.sum`), then `go mod tidy`.
- **An image:** change the tag in the `Dockerfile` or `compose.yaml` and
  replace the digest with the one the registry reports for that tag
  (e.g. `docker buildx imagetools inspect <image>:<tag>`).

The tests in `internal/pins` fail if a pin starts to float, if the
`Dockerfile`'s Go release differs from `go.mod`'s, or if the Postgres image is
named anywhere but `compose.yaml`.
