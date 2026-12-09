FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS build
ARG TARGETOS TARGETARCH
# The digests of the loader, and of the installer's and the burn-in image's
# SHA256SUMS, in the boot image the same publish run built. The publish
# workflow reads them from that image with hack/boot-https/published-digests.
# The site expects the endpoint to serve exactly these. A build without them,
# as a local one is, takes them from the site's settings instead.
ARG HTTPS_BOOT_LOADER_DIGEST=""
ARG HTTPS_BOOT_INSTALLER_DIGEST=""
ARG HTTPS_BOOT_BURNIN_DIGEST=""
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath \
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
