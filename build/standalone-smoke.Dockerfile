FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
# The session phase runs the customer's connector, and the standalone root
# runs the BMC session relay from this image.
RUN for command in fleet-standalone-smoke datumctl-metal-bmc fleet-bmc-relay; do \
      CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags='-s -w' -o /out/$command ./cmd/$command || exit 1; \
    done

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/fleet-standalone-smoke /out/datumctl-metal-bmc /out/fleet-bmc-relay /
ENTRYPOINT ["/fleet-standalone-smoke"]
