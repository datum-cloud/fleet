/* Fleet HTTPS boot: HTTPS is the only download protocol, and EFI image
 * support stays on so the loader can start an EFI-stub installer kernel. */
#undef DOWNLOAD_PROTO_HTTP
#undef DOWNLOAD_PROTO_TFTP
#undef DOWNLOAD_PROTO_FILE
#undef SANBOOT_PROTO_AOE
#undef SANBOOT_PROTO_FCP
#undef SANBOOT_PROTO_HTTP
#undef SANBOOT_PROTO_IB_SRP
#undef SANBOOT_PROTO_ISCSI
#undef NET_PROTO_IPV6
#undef IMAGE_EFISIG
#undef BANNER_TIMEOUT
#define BANNER_TIMEOUT 0
