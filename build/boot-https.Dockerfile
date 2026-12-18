# syntax=docker/dockerfile:1.7
# check=skip=FromPlatformFlagConstDisallowed
# The HTTPS boot service: fleet-boot-https, one iPXE loader built from
# pinned source with an embedded script and one trusted root, the installer
# and the burn-in image.
# The root is the committed public certificate build/boot-https/roots/
# <BOOT_ROOT>.pem, or the build context named bootroot that
# hack/boot-https/build-loader passes. It is never a placeholder and never
# a key. A published image takes BOOT_ROOT and BOOT_ADDRESS from
# hack/boot-https/publish-inputs, which gives each publish line its own.
# The loader stage always runs as linux/amd64 with the snapshot's native gcc,
# whatever the build host or target platform, so every builder compiles the
# same source with the same compiler build and every image carries the same
# x86-64 EFI loader.
#
# The image also carries the boot files of the generations before its own,
# so an endpoint serves a window that an earlier version opened. They come
# from PREVIOUS_IMAGE, the boot image published before this one on the same
# publish line, which hack/boot-https/previous-image names by digest for the
# publish workflow, after verifying the build record of that digest. Every
# other build leaves it at scratch and carries
# nothing. BOOT_GENERATIONS is how many generations an image holds, its own
# included. The stages that build this image's own loader, installer and
# burn-in image never read PREVIOUS_IMAGE, so their digests do not depend on
# what is carried.
ARG BOOT_ROOT
ARG PREVIOUS_IMAGE=scratch
FROM --platform=linux/amd64 ${PREVIOUS_IMAGE} AS previous
FROM scratch AS bootroot
ARG BOOT_ROOT
COPY build/boot-https/roots/${BOOT_ROOT}.pem /root.pem

FROM --platform=linux/amd64 docker.io/library/debian:bookworm-20251117-slim@sha256:b4aa902587c2e61ce789849cb54c332b0400fe27b1ee33af4669e1f7e7c3e22f AS loader-build
ARG IPXE_COMMIT=12798ec29aa8a64d8675c4378b99f5fe28447afb
ARG DEBIAN_SNAPSHOT=20251117T000000Z
ARG BOOT_ADDRESS
ENV SOURCE_DATE_EPOCH=1772812135 LC_ALL=C TZ=UTC DEBIAN_FRONTEND=noninteractive
RUN rm -f /etc/apt/sources.list.d/debian.sources \
 && echo "deb [check-valid-until=no] http://snapshot.debian.org/archive/debian/${DEBIAN_SNAPSHOT} bookworm main" > /etc/apt/sources.list \
 && apt-get -o Acquire::Retries=5 -o APT::Sandbox::User=root update \
 && apt-get -o APT::Sandbox::User=root install -y --no-install-recommends ca-certificates git make perl openssl gcc libc6-dev liblzma-dev binutils \
 && rm -rf /var/lib/apt/lists/* \
 && test "$(dpkg --print-architecture)" = amd64 \
 && { gcc -dumpmachine; dpkg-query -W -f '${Package}=${Version}\n' gcc gcc-12 binutils libc6-dev; } > /toolchain
RUN test -n "$BOOT_ADDRESS" && git clone --quiet --branch v2.0.0 --depth 1 https://github.com/ipxe/ipxe.git /ipxe && test "$(git -C /ipxe rev-parse HEAD)" = "$IPXE_COMMIT"
COPY build/boot-https/general.h /ipxe/src/config/local/general.h
COPY build/boot-https/crypto.h /ipxe/src/config/local/crypto.h
COPY build/boot-https/diag.ipxe.in /work/diag.ipxe.in
COPY hack/boot-https/lint-diag-script /work/lint-diag-script
COPY --from=bootroot root.pem /work/root.pem
WORKDIR /ipxe/src
RUN sed "s/@BOOT_ADDRESS@/${BOOT_ADDRESS}/g" /work/diag.ipxe.in > /work/diag.ipxe \
 && bash /work/lint-diag-script /work/diag.ipxe "$BOOT_ADDRESS" \
 && openssl x509 -in /work/root.pem -noout \
 && test "$(grep -c 'BEGIN CERTIFICATE' /work/root.pem)" = 1 \
 && ! grep -q 'PRIVATE KEY' /work/root.pem \
 && make -j"$(nproc)" bin-x86_64-efi/snponly.efi EMBED=/work/diag.ipxe TRUST=/work/root.pem CERT=/work/root.pem \
 && mkdir -p /out \
 && cp bin-x86_64-efi/snponly.efi /out/ipxe.efi \
 && cp /work/root.pem /out/root.pem \
 && cp /work/diag.ipxe /out/diag.ipxe \
 && cp /toolchain /out/TOOLCHAIN \
 && cd /out && sha256sum ipxe.efi root.pem diag.ipxe TOOLCHAIN > SHA256SUMS
RUN mkdir -p /licenses/ipxe \
 && git -C /ipxe rev-parse HEAD > /licenses/ipxe/COMMIT \
 && nm bin-x86_64-efi/snponly.efi.tmp | awk '$3 ~ /^__licence__/ { sub(/^__licence__/, "", $3); sub(/__.*/, "", $3); print $3 }' | sort -u > /licenses/ipxe/LICENCES \
 && test -s /licenses/ipxe/LICENCES \
 && cp /ipxe/COPYING /ipxe/COPYING.GPLv2 /ipxe/COPYING.UBDL /licenses/ipxe/ \
 && git -C /ipxe archive --format=tar --prefix="ipxe-${IPXE_COMMIT}/" -o /tmp/ipxe.tar HEAD \
 && gzip -9n < /tmp/ipxe.tar > "/licenses/ipxe/ipxe-${IPXE_COMMIT}.tar.gz" \
 && rm /tmp/ipxe.tar

FROM scratch AS loader
COPY --from=loader-build /out/ /

# The HTTPS OS installer: a Debian kernel and an initramfs that is a whole
# small Debian root running fleet-install, published as /boot/installer/
# {vmlinuz,installer.cpio.gz,SHA256SUMS}. Like the loader it is built for
# linux/amd64 only, from the same pinned Debian snapshot, and every file in
# the archive carries a fixed time, so rebuilds give the same SHA256SUMS.
# The installer trusts the boot root baked in below to fetch its config.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS installer-go
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,id=fleet-go-mod,target=/go/pkg/mod go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN --mount=type=cache,id=fleet-go-mod,target=/go/pkg/mod --mount=type=cache,id=fleet-go-build,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o /out/fleet-install ./cmd/fleet-install

FROM --platform=linux/amd64 docker.io/library/debian:bookworm-20251117-slim@sha256:b4aa902587c2e61ce789849cb54c332b0400fe27b1ee33af4669e1f7e7c3e22f AS installer-root
ARG INSTALLER_DEBIAN_SNAPSHOT=20251117T000000Z
ENV LC_ALL=C TZ=UTC DEBIAN_FRONTEND=noninteractive
RUN rm -f /etc/apt/sources.list.d/debian.sources \
 && echo "deb [check-valid-until=no] http://snapshot.debian.org/archive/debian/${INSTALLER_DEBIAN_SNAPSHOT} bookworm main" > /etc/apt/sources.list \
 && apt-get -o Acquire::Retries=5 -o APT::Sandbox::User=root update \
 && dpkg-divert --local --rename --add /usr/sbin/update-initramfs \
 && ln -s /bin/true /usr/sbin/update-initramfs \
 && apt-get -o APT::Sandbox::User=root install -y --no-install-recommends linux-image-amd64 kmod busybox-static ca-certificates efibootmgr gdisk util-linux mount \
 && kernel=$(ls /lib/modules) && test "$(echo "$kernel" | wc -w)" = 1 \
 && cd "/lib/modules/$kernel/kernel" \
 && rm -rf drivers/gpu drivers/media drivers/staging drivers/iio drivers/bluetooth drivers/net/wireless sound net/wireless net/mac80211 net/bluetooth \
 && depmod -a "$kernel" \
 && rm -f /vmlinuz /vmlinuz.old /initrd.img /initrd.img.old \
 && cp "/boot/vmlinuz-$kernel" /vmlinuz \
 && dpkg-query -W -f '${Package}=${Version}\n' > /usr/share/fleet-install-packages \
 && mv /usr/share/doc /debian-licenses \
 && dpkg-query -W -f '${Package}\t${Version}\t${source:Package}\t${source:Version}\t${Built-Using}\n' > /debian-licenses/PACKAGES \
 && echo "$INSTALLER_DEBIAN_SNAPSHOT" > /debian-licenses/SNAPSHOT \
 && rm -rf /boot/* /var/lib/apt/lists/* /var/cache/apt/* /var/cache/debconf/*-old /var/cache/ldconfig/aux-cache /var/lib/dpkg/*-old \
    /var/lib/initramfs-tools /var/log/* /usr/share/man /usr/share/info /usr/share/locale /usr/share/lintian
COPY --chmod=755 build/installer/init /init
COPY --chmod=755 build/installer/udhcpc /usr/share/fleet-install/udhcpc
COPY --chmod=755 --from=installer-go /out/fleet-install /usr/local/sbin/fleet-install
COPY --chmod=644 --from=bootroot root.pem /etc/fleet-install/boot-root.pem

FROM --platform=linux/amd64 docker.io/library/debian:bookworm-20251117-slim@sha256:b4aa902587c2e61ce789849cb54c332b0400fe27b1ee33af4669e1f7e7c3e22f AS installer-build
ARG INSTALLER_DEBIAN_SNAPSHOT=20251117T000000Z
ARG INSTALLER_EPOCH=1772812135
ENV LC_ALL=C TZ=UTC DEBIAN_FRONTEND=noninteractive
RUN rm -f /etc/apt/sources.list.d/debian.sources \
 && echo "deb [check-valid-until=no] http://snapshot.debian.org/archive/debian/${INSTALLER_DEBIAN_SNAPSHOT} bookworm main" > /etc/apt/sources.list \
 && apt-get -o Acquire::Retries=5 -o APT::Sandbox::User=root update \
 && apt-get -o APT::Sandbox::User=root install -y --no-install-recommends cpio \
 && rm -rf /var/lib/apt/lists/*
COPY --from=installer-root / /rootfs/
RUN mkdir -p /out && mv /rootfs/vmlinuz /out/vmlinuz \
 && cd /rootfs && rm -rf dev/* proc/* sys/* run/* tmp/* etc/hostname etc/hosts etc/resolv.conf debian-licenses \
 && : > etc/resolv.conf \
 && test -x init && test -x usr/local/sbin/fleet-install && test -s etc/fleet-install/boot-root.pem \
 && find . -exec touch -h -d "@${INSTALLER_EPOCH}" {} + \
 && find . -mindepth 1 | sort | cpio --quiet --reproducible -o -H newc -R 0:0 | gzip -6 -n > /out/installer.cpio.gz \
 && touch -d "@${INSTALLER_EPOCH}" /out/vmlinuz /out/installer.cpio.gz \
 && cd /out && sha256sum installer.cpio.gz vmlinuz > SHA256SUMS && touch -d "@${INSTALLER_EPOCH}" SHA256SUMS

FROM scratch AS installer
COPY --from=installer-build /out/ /

# The burn-in image: the installer's kernel and root with fleet-burnin in
# place of fleet-install, published as /boot/burnin/{vmlinuz,burnin.cpio.gz,
# SHA256SUMS}. Every storage and filesystem module is removed, so no block
# device exists once it boots. efibootmgr, gdisk and the partitioning,
# filesystem, swap, loop and discard tools are removed too;
# hack/burnin/check-no-storage fails the build if one it lists is left.
# These stages only read the installer's stages, so the installer's files
# stay as they were.
FROM installer-go AS burnin-go
RUN --mount=type=cache,id=fleet-go-mod,target=/go/pkg/mod --mount=type=cache,id=fleet-go-build,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o /out/fleet-burnin ./cmd/fleet-burnin

FROM installer-root AS burnin-root
RUN kernel=$(ls /lib/modules) && test "$(echo "$kernel" | wc -w)" = 1 \
 && dpkg --purge efibootmgr gdisk \
 && cd "/lib/modules/$kernel/kernel" \
 && rm -rf fs drivers/nvme drivers/ata drivers/scsi drivers/md drivers/block drivers/usb/storage drivers/mmc drivers/memstick \
    drivers/mtd drivers/nvdimm drivers/cdrom drivers/message drivers/target drivers/ufs drivers/firewire \
 && depmod -a "$kernel" \
 && for dir in /usr/sbin /usr/bin /usr/local/sbin /usr/local/bin /sbin /bin; do (cd "$dir" && rm -f \
      wipefs blkdiscard blkzone blockdev mkswap swapon swapoff swaplabel losetup fstrim fsfreeze fdisk sfdisk cfdisk \
      partx addpart delpart resizepart parted mkfs mkfs.* fsck fsck.* mke2fs mklost+found tune2fs resize2fs debugfs \
      dumpe2fs e2* e4crypt e4defrag badblocks zramctl shred isosize); done \
 && rm -rf /init /usr/local/sbin/fleet-install /etc/fleet-install /usr/share/fleet-install /usr/share/fleet-install-packages \
 && dpkg-query -W -f '${Package}=${Version}\n' > /usr/share/fleet-burnin-packages \
 && rm -rf /var/cache/debconf/*-old /var/cache/ldconfig/aux-cache /var/lib/dpkg/*-old /var/log/*
COPY --chmod=755 build/burnin/init /init
COPY --chmod=755 build/installer/udhcpc /usr/share/fleet-burnin/udhcpc
COPY --chmod=755 --from=burnin-go /out/fleet-burnin /usr/local/sbin/fleet-burnin
COPY --chmod=644 --from=bootroot root.pem /etc/fleet-burnin/boot-root.pem

FROM installer-build AS burnin-build
ARG INSTALLER_EPOCH=1772812135
RUN rm -rf /rootfs /out
COPY --from=burnin-root / /rootfs/
COPY --chmod=755 hack/burnin/check-no-storage /usr/local/bin/check-no-storage
RUN mkdir -p /out && mv /rootfs/vmlinuz /out/vmlinuz \
 && cd /rootfs && rm -rf dev/* proc/* sys/* run/* tmp/* etc/hostname etc/hosts etc/resolv.conf debian-licenses \
 && : > etc/resolv.conf \
 && test -x init && test -x usr/local/sbin/fleet-burnin && test -s etc/fleet-burnin/boot-root.pem \
 && find . -exec touch -h -d "@${INSTALLER_EPOCH}" {} + \
 && find . -mindepth 1 | sort | cpio --quiet --reproducible -o -H newc -R 0:0 | gzip -6 -n > /out/burnin.cpio.gz \
 && check-no-storage /out/burnin.cpio.gz \
 && touch -d "@${INSTALLER_EPOCH}" /out/vmlinuz /out/burnin.cpio.gz \
 && cd /out && sha256sum burnin.cpio.gz vmlinuz > SHA256SUMS && touch -d "@${INSTALLER_EPOCH}" SHA256SUMS

FROM scratch AS burnin
COPY --from=burnin-build /out/ /

FROM --platform=linux/amd64 docker.io/library/debian:bookworm-20251117-slim@sha256:b4aa902587c2e61ce789849cb54c332b0400fe27b1ee33af4669e1f7e7c3e22f AS licenses
COPY --chmod=755 hack/boot-https/collect-licenses /usr/local/bin/collect-licenses
COPY --from=loader-build /licenses/ipxe/ /in/ipxe/
COPY --from=loader-build /out/diag.ipxe /out/root.pem /out/TOOLCHAIN /in/ipxe/build/
COPY build/boot-https/general.h build/boot-https/crypto.h build/boot-https.Dockerfile /in/ipxe/build/
COPY --from=installer-root /debian-licenses/SNAPSHOT /debian-licenses/PACKAGES /in/debian/
COPY --from=installer-root /debian-licenses/ /in/debian/doc/
COPY --from=installer-root /usr/share/common-licenses/ /in/debian/common-licenses/
COPY --from=installer-root /usr/share/fleet-install-packages /in/debian/installer-packages
COPY --from=burnin-root /usr/share/fleet-burnin-packages /in/debian/burnin-packages
COPY build/boot-https/license-reference-exceptions /in/reference-exceptions
COPY NOTICE /in/NOTICE
RUN collect-licenses /in /out

# /boot as the image ships it: this build's own generation where it always
# was, and the earlier generations under /boot/previous in directories named
# by their digest, with /boot/GENERATIONS listing them newest first.
# hack/boot-https/carry-generations checks every carried file against the
# digest it is named by and fails the build on a mismatch. It carries each
# earlier generation's license folder with it, and
# hack/boot-https/check-boot-notices fails the build when a served boot
# file has no notices and source. Like the loader
# it runs as linux/amd64 whatever the target platform, so every platform of
# the image carries the same files.
FROM --platform=linux/amd64 docker.io/library/debian:bookworm-20251117-slim@sha256:b4aa902587c2e61ce789849cb54c332b0400fe27b1ee33af4669e1f7e7c3e22f AS generations
ARG BOOT_ADDRESS
ARG BOOT_GENERATIONS=3
ARG INSTALLER_EPOCH=1772812135
COPY --chmod=755 hack/boot-https/carry-generations /usr/local/bin/carry-generations
COPY --chmod=755 hack/boot-https/check-boot-notices /usr/local/bin/check-boot-notices
COPY --from=loader-build /out/ /boot/
COPY --from=installer-build /out/ /boot/installer/
COPY --from=burnin-build /out/ /boot/burnin/
COPY --from=licenses /out/ /notices/
RUN --mount=type=bind,from=previous,source=/,target=/previous \
    carry-generations /previous/boot /boot "$BOOT_ADDRESS" "$BOOT_GENERATIONS" /previous/usr/share/doc/fleet-boot-https /notices \
 && check-boot-notices /boot /notices \
 && find /boot/previous /boot/GENERATIONS /notices/previous /notices/BOOT-FILES.tsv -exec touch -h -d "@${INSTALLER_EPOCH}" {} +

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS server-build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,id=fleet-go-mod,target=/go/pkg/mod go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN --mount=type=cache,id=fleet-go-mod,target=/go/pkg/mod --mount=type=cache,id=fleet-go-build,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags='-s -w' -o /out/fleet-boot-https ./cmd/fleet-boot-https

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=server-build /out/fleet-boot-https /usr/local/bin/fleet-boot-https
COPY --from=generations /boot/ /boot/
COPY --from=generations /notices/ /usr/share/doc/fleet-boot-https/
ENTRYPOINT ["/usr/local/bin/fleet-boot-https"]
