# SynAgent: one image, several modes (web | worker | migrate | mailcheck), plus a small
# separate image for the US relay (cmd/usrelay), built with --target usrelay.
#
# The build stage runs on the build platform and cross-compiles, so building the
# linux/arm64 image for the Graviton node from an amd64 laptop needs no emulation.
#
#   docker buildx build --platform linux/arm64 -t synagent:dev --load .

# The app's web build, embedded in the binary and served at /app.
FROM --platform=$BUILDPLATFORM node:24-bookworm-slim AS webapp
WORKDIR /mobile
COPY mobile/package.json mobile/package-lock.json ./
RUN npm ci
COPY mobile ./
RUN npx expo export --platform web --output-dir /out

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS go
ARG TARGETOS=linux
ARG TARGETARCH=arm64
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY --from=webapp /out ./internal/httpapi/webapp
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/synagent ./cmd/synagent && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/migrate-us-to-cn ./cmd/migrate-us-to-cn

# The US relay: no web app, no database, one small binary. It is imported into the AWS node's
# containerd by deploy/us-relay/deploy.sh, so no registry is involved.
#   docker buildx build --platform linux/arm64 --target usrelay -t synagent-relay:dev --load .
FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS relaybuild
ARG TARGETOS=linux
ARG TARGETARCH=arm64
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/usrelay ./cmd/usrelay
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/usrelay ./cmd/usrelay

FROM gcr.io/distroless/static-debian12:nonroot AS usrelay
COPY --from=relaybuild /out/usrelay /usrelay
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usrelay"]

# distroless/static: CA certificates and tzdata, no shell, runs as nonroot.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=go /out/synagent /synagent
COPY --from=go /out/migrate-us-to-cn /migrate-us-to-cn
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/synagent"]
