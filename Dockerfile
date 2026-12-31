# tfbraid without an engine. Add terraform or tofu in an image of your own:
# which engine and which version is your choice, and Terraform's licence does
# not allow everyone to pass it on. See docs/usage.md.

# The build runs on the machine's own architecture and compiles for the target.
# The Go version is the one that go.mod names: see CONTRIBUTING.md.
# Each image is named by its tag and by the digest of its index, which has
# every platform. The digest is what is fetched; the tag says what it is.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN test "$(go env GOVERSION)" = "$(sed -n 's/^toolchain //p' go.mod)"
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /tfbraid ./cmd/tfbraid

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
# git: tfbraid reads the base and the change from the repository.
# Each package is named by its version. Alpine keeps one version of a package
# in a branch, so the build fails when that one is replaced, and the version
# here is moved then: see CONTRIBUTING.md.
RUN apk add --no-cache ca-certificates=20261020-r0 git=2.56.1-r0
COPY --from=build /tfbraid /usr/local/bin/tfbraid
ENTRYPOINT ["tfbraid"]
