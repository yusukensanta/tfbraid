# tfbraid without an engine. Add terraform or tofu in an image of your own:
# which engine and which version is your choice, and Terraform's licence does
# not allow everyone to pass it on. See docs/usage.md.

# The build runs on the machine's own architecture and compiles for the target.
# The Go version is the one that go.mod names: see CONTRIBUTING.md.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN test "$(go env GOVERSION)" = "$(sed -n 's/^toolchain //p' go.mod)"
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /tfbraid ./cmd/tfbraid

FROM alpine:3.25
# git: tfbraid reads the base and the change from the repository.
RUN apk add --no-cache ca-certificates git
COPY --from=build /tfbraid /usr/local/bin/tfbraid
ENTRYPOINT ["tfbraid"]
