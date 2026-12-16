# syntax=docker/dockerfile:1

# Builder and runtime images are digest-pinned; refresh both digests
# together on any toolchain or base-image bump.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:5f45016684b61f62471a0fb44e9f5db16a4583df2cd2897c8e601123415c124d AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH VERSION=unknown
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.buildVersion=$VERSION" -o /tinfoil-proxy .

# The apk version constraint is the check: an unsatisfiable constraint fails
# the build, so a stale trust store cannot ship silently.
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
RUN apk add --no-cache 'ca-certificates>=20261020-r0'
COPY --from=build /tinfoil-proxy /usr/bin/tinfoil-proxy
# Run unprivileged. The numeric ID has no passwd entry or home directory, so
# set TINFOIL_USER_CACHE_SECRET to keep one prompt-cache scope across restarts.
USER 65532:65532
EXPOSE 3301
ENTRYPOINT ["/usr/bin/tinfoil-proxy"]
# Bind to all interfaces by default so the proxy is reachable from a published
# port. Keep it loopback-only on the host with `-p 127.0.0.1:3301:3301`.
CMD ["--bind", "0.0.0.0", "--allowed-host", "tinfoil"]
