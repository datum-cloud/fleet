# Operator network acceptance (not implemented)

The experimental v3 installer proves bounded boot identity, not network
correctness. The disposable VM additionally tests a separate management key.
Neither result qualifies a production network: networkQualified remains false.

The unused synthetic all-address dual-stack checker and LACP snapshot helper
were removed from the MVP. They had no production or VM executor callers and no
authenticated host/switch evidence collector. Their tests were removed with that
code, not used to waive a production safety gate. Configuration compilation and
installation-time source/claim ownership checks remain intact.

Before accepting a real network, an authorized operator must retain evidence
bound to the exact Device, installation/configuration digest, boot and approved
network inputs. The required policy and authenticated acceptance API do not yet
exist; this checklist does not grant authority or clear a custody hold.

- Confirm permanent member identities, operational MACs, VLANs and switch ports.
- Observe negotiated LACP and forwarding on intended host/switch members when
  the approved profile requires a bond; test failure and recovery.
- Test tagged/untagged traffic and guest-originated routing and DNS under the
  approved IPv4/IPv6 policy. Do not infer them from one successful SSH session.
- Verify bootstrap-to-runtime transition, lease/claim behavior and later reboot.
- Retain source identity, timestamps and raw observations; incomplete evidence
  remains unqualified. Do not manufacture observations from desired config.

See the [v3 contract](../../../docs/development/runtime-handoff-v2.md) and
[disposable VM limitations](../acceptance-vm/README.md). Unknown execution,
cleanup or acceptance never implies installation success or reusable capacity.
