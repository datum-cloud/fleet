FROM --platform=$BUILDPLATFORM golang:1.26.4-alpine@sha256:3ad57304ad93bbec8548a0437ad9e06a455660655d9af011d58b993f6f615648 AS build
ARG TARGETARCH
ARG VERSION=v0.0.0-dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/fleet-talos-report ./cmd/fleet-talos-report
COPY build/talos-extension/ /ext/
RUN apk add --no-cache gettext \
    && mkdir -p /out/rootfs/usr/local/etc/containers /out/rootfs/usr/local/lib/containers/fleet-first-boot-report \
    && VERSION=${VERSION} envsubst '${VERSION}' < /ext/manifest.yaml > /out/manifest.yaml \
    && cp /ext/fleet-first-boot-report.yaml /out/rootfs/usr/local/etc/containers/ \
    && cp /out/fleet-talos-report /out/rootfs/usr/local/lib/containers/fleet-first-boot-report/fleet-talos-report

FROM scratch
COPY --from=build /out/manifest.yaml /manifest.yaml
COPY --from=build /out/rootfs/ /rootfs/
