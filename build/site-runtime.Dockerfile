FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETOS TARGETARCH
# The digests of the loader, and of the installer's and the burn-in image's
# SHA256SUMS, in the boot image the same publish run built. The publish
# workflow reads them from a build of those boot stages alone with
# hack/boot-https/built-digests, and publishes no bundle unless the boot image
# serves exactly these.
# The site expects the endpoint to serve exactly these. A build without them,
# as a local one is, takes them from the site's settings instead.
ARG HTTPS_BOOT_LOADER_DIGEST=""
ARG HTTPS_BOOT_INSTALLER_DIGEST=""
ARG HTTPS_BOOT_BURNIN_DIGEST=""
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,id=fleet-go-mod,target=/go/pkg/mod go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN --mount=type=cache,id=fleet-go-mod,target=/go/pkg/mod --mount=type=cache,id=fleet-go-build,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags="-s -w -X go.datum.net/fleet/internal/httpsboot.buildLoaderDigest=${HTTPS_BOOT_LOADER_DIGEST} -X go.datum.net/fleet/internal/httpsboot.buildInstallerDigest=${HTTPS_BOOT_INSTALLER_DIGEST}" \
    -o /out/fleet-multiplane ./cmd/fleet-multiplane

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG HTTPS_BOOT_LOADER_DIGEST=""
ARG HTTPS_BOOT_INSTALLER_DIGEST=""
ARG HTTPS_BOOT_BURNIN_DIGEST=""
# The same digests, readable from the registry without pulling the image:
# hack/commissioning-request reads them to write a plan or name an installer.
LABEL net.datum.fleet.https-boot.loader-digest="${HTTPS_BOOT_LOADER_DIGEST}" \
      net.datum.fleet.https-boot.installer-digest="${HTTPS_BOOT_INSTALLER_DIGEST}" \
      net.datum.fleet.https-boot.burnin-digest="${HTTPS_BOOT_BURNIN_DIGEST}"
COPY --from=build /out/fleet-multiplane /usr/local/bin/fleet-multiplane
ENV FLEET_SITE_PROVIDER=redfish
ENTRYPOINT ["/usr/local/bin/fleet-multiplane"]
