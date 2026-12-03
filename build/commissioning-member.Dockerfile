FROM --platform=$BUILDPLATFORM golang:1.26.4-alpine@sha256:3ad57304ad93bbec8548a0437ad9e06a455660655d9af011d58b993f6f615648 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags='-s -w -X main.memberProfile=commissioning' -o /out/member ./cmd/fleet-multiplane
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags='-s -w' -o /out/dispatch ./cmd/fleet-member-dispatch
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags='-s -w' -o /out/observer ./cmd/fleet-fence-observer

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/member /usr/local/bin/member
COPY --from=build /out/dispatch /usr/local/bin/fleet-member-dispatch
COPY --from=build /out/observer /usr/local/bin/fleet-fence-observer
ENV FLEET_SITE_PROVIDER=redfish
ENTRYPOINT ["/usr/local/bin/member"]
