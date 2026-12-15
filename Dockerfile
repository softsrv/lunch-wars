# Build and test image. The Go release below must equal the `toolchain` line
# in go.mod (the one owner of the release); the check step enforces it.
FROM golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f

# Never download another Go: the image's own Go is the one that builds.
ENV GOTOOLCHAIN=local

WORKDIR /src

COPY go.mod go.sum ./

# Fail the image build when the image's Go differs from go.mod's toolchain
# release (also fails when go.mod has no toolchain line).
RUN test "$(go env GOVERSION)" = "$(awk '/^toolchain /{print $2}' go.mod)"

RUN go mod download

COPY . .

RUN go build ./...

CMD ["go", "test", "./..."]
