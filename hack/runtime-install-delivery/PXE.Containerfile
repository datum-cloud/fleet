FROM --platform=linux/amd64 debian:bookworm-slim@sha256:734a72b3d6142a71993b4bc580ca01d8ca687f77a2c422d96a961d3376b179bc AS bootloader
RUN apt-get update && apt-get install -y --no-install-recommends grub-efi-amd64-bin grub-common ovmf && rm -rf /var/lib/apt/lists/*
RUN printf 'serial --unit=0 --speed=115200\nterminal_output serial\nnet_bootp\nconfigfile (tftp,10.0.2.2)/grub.cfg\n' > /bootstrap.cfg && mkdir /out && grub-mkstandalone -O x86_64-efi --modules='efinet net tftp linux normal configfile serial terminal' --locales='' --fonts='' -o /out/bootx64.efi 'boot/grub/grub.cfg=/bootstrap.cfg' && cp /usr/share/OVMF/OVMF_CODE.fd /out/edk2-x86_64-code.fd && cp /usr/share/OVMF/OVMF_VARS.fd /out/edk2-i386-vars.fd && cd /out && sha256sum bootx64.efi edk2-x86_64-code.fd edk2-i386-vars.fd > SHA256SUMS && dpkg-query -W > packages.tsv
FROM scratch AS artifacts
COPY --from=bootloader /out/ /
