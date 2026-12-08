FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS build
ARG TARGETOS TARGETARCH
RUN apk add --no-cache git
WORKDIR /src
COPY third_party/idrac_exporter/REVISION /upstream-revision
RUN revision=$(cat /upstream-revision) && printf '%s\n' "$revision" | grep -Eq '^[0-9a-f]{40}$' \
 && git init . && git fetch --depth=1 https://github.com/mrlhansen/idrac_exporter.git "$revision" \
 && test "$(git rev-parse FETCH_HEAD)" = "$revision" \
 && git archive FETCH_HEAD | tar -x
COPY third_party/idrac_exporter/overlay/ /overlay/
COPY internal/hardwarequalification/ /src/internal/hardwarequalification/
COPY internal/hardwaretelemetryadmission/ /src/internal/hardwaretelemetryadmission/
COPY internal/hardwaretelemetryexecutor/ /src/internal/hardwaretelemetryexecutor/
RUN sed -i 's|go.datum.net/fleet/internal/|github.com/mrlhansen/idrac_exporter/internal/|g' /src/internal/hardwaretelemetryexecutor/*.go
RUN find /overlay -name '*.go.txt' | while read file; do relative=${file#/overlay/}; destination=/src/${relative%.txt}; mkdir -p "$(dirname "$destination")"; cp "$file" "$destination"; done
RUN test "$(go list -mod=readonly -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./internal/hardwarequalification | sed '/^$/d')" = github.com/mrlhansen/idrac_exporter/internal/hardwarequalification \
 && go test -mod=readonly ./internal/hardwarequalification ./internal/hardwaretelemetryadmission ./internal/hardwaretelemetryexecutor ./internal/collector ./cmd/fleet-telemetry \
 && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -mod=readonly -trimpath -ldflags='-s -w' -o /out/fleet-hardware-telemetry ./cmd/fleet-telemetry

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/fleet-hardware-telemetry /fleet-hardware-telemetry
COPY --from=build /src/LICENSE /usr/share/licenses/idrac_exporter/LICENSE
COPY third_party/idrac_exporter/NOTICE /usr/share/licenses/idrac_exporter/NOTICE
ENTRYPOINT ["/fleet-hardware-telemetry"]
