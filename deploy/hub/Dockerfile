# syntax=docker/dockerfile:1

# Build the single crucible binary with cgo disabled so it runs in a static
# distroless image. The build context is the repository root.
FROM golang:1.27-alpine@sha256:cf2fc05a29c7c40e7e14c6528ed5ca016d2b82daa1104c8004d9679589c7ed4d AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

# The hub package is embedded by internal/hubsetup, so its Go files and the
# embedded Compose template must be in the build context too. Only those files
# are copied; the hub folder's .env, secrets and README never enter the image.
COPY deploy/hub/embed.go deploy/hub/compose.yaml ./deploy/hub/

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/crucible ./cmd/crucible

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

COPY --from=build /out/crucible /usr/local/bin/crucible

ENTRYPOINT ["/usr/local/bin/crucible"]
