FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS build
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
