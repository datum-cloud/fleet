# Fleet operations guide

[Product overview](../README.md) · [Functionality](../functionality/README.md) ·
[Architecture](../architecture/README.md) · [Troubleshooting](../troubleshooting/README.md)

These guides help you develop, test, deploy and diagnose Fleet. What is safe to
run in production is stated once, in the
[implementation status](../development/README.md#production-readiness). Follow
each guide's prerequisites and commands.

## Local and lab

| Task | Guide |
| --- | --- |
| Build, test and run the simulator | [Build, test and run](../development/README.md#build-test-and-run) |
| Allocate, install, release with a wipe and reuse on a kind cluster | [Standalone smoke](standalone-smoke.md) |
| Run the local VM site that the multi-plane run drives | [Local VM site](local-vm.md) |
| Review proposed adversarial checks for the local VM site | [Local VM adversarial validation](local-vm-adversarial-validation.md) |
| Run Milo, Karmada, the custody coordinator and a cell end to end | [Multi-plane acceptance](multiplane.md) (`task multiplane:acceptance`) |
| See how Flux installs each local cluster | [Flux-reconciled local environment](gitops.md) |
| Drive the same pipeline through Redfish | [Redfish lab](redfish-lab.md) (`task multiplane:redfish-acceptance`) |
| Run a cell's site process | [Site execution](site-execution.md) |
| Validate Milo acceptance packaging and evidence | [Milo acceptance harness](../../test/acceptance/milo/README.md), [GitHub execution boundary](../../test/acceptance/milo/github-environment.md) |

## Hardware

| Task | Guide |
| --- | --- |
| Plan a rack slot and register the server bound to it | [Planning and registering physical devices](physical-inventory.md) |
| Record what each BMC reports | [BMC discovery](bmc-discovery.md) |
| Run the HTTPS boot endpoint | [Boot endpoint](boot-endpoint.md) |
| Prove one Device can UEFI HTTP boot a verified loader | [HTTPS boot diagnostic](https-boot-diagnostic.md) |
| Burn a server in and make its capacity Prepared | [HTTPS burn-in](https-burnin.md) |
| Install an OS on a physical server | [HTTPS OS install](https-install.md) |
| Publish DHCP reservations for network boot | [Boot network](boot-network.md) |
| Attach a Machine's interfaces to customer networks | [Network attachment](network-attachment.md) |
| Compare an import snapshot with inventory offline | [Import diagnostic](import-diagnostic.md) |
| Build the installer image | [Installer build](../../hack/installer/README.md) |
| Prove DHCP isolation | [Isolated DHCP proof](../../hack/dhcp/isolated-proof.md), [isolated site overlay](../../config/site/dhcp/isolated/README.md) |
| Deploy hardware telemetry | [Telemetry deployment](../../config/hardware-telemetry/README.md), [telemetry network](../../config/hardware-telemetry/network/README.md) |

## Deploy

| Task | Guide |
| --- | --- |
| Choose a manifest root and supply environment inputs | [Deployment manifests](../../config/README.md) |
| Run the manager across consuming projects | [Project discovery](../../config/README.md#project-discovery), [the manager](../development/manager.md) |
| Run synthetic or physical staging | [Environment-owned inputs](../../config/README.md#environment-owned-inputs), [unverified handoff](../../config/README.md#unverified-handoff) |
| Route a provider's physical Devices through a hub | [Routing a provider's physical devices](site-execution.md#routing-a-providers-physical-devices) |
| Install the portal plugins | [Staff plugin](../../ui/provider/README.md), [customer plugin](../../ui/consumer/README.md) |

Fleet publishes separate manifest roots for the Milo root control plane and the
management cluster, and the two must be reconciled independently. Environment
configuration, credentials and image selection belong to the deploying
repository. Never commit credentials, kubeconfigs or provider tokens; share the
acceptance tool's sanitized results, not raw logs.

## Diagnose

Start with the [troubleshooting guide](../troubleshooting/README.md), which maps
symptoms to runbooks.

To diagnose an unready manager, compare the projects with an Active `metal`
ServiceConsumer against the `consumer_provider_engaged_clusters` metric and the
`/readyz` message. It names the first project that is not engaged or not
synced, and a project that does not serve every API the manager watches never
engages. A Machine with `RequestResolved=False` reports `ProfileNotFound`,
`ProfileDeleting` or `ProfileInvalid`. A Machine with no condition is in a
project the manager has not engaged. A project that leaves the consumer set is
no longer reconciled and keeps its custody; engaging it again resumes.

Before turning on provider effects, read the
[implementation gaps](../development/README.md#explicit-gaps), the
[readiness boundary](../../config/README.md#current-readiness-boundary), the
[roadmap](../development/roadmap.md), the
[acceptance requirements](../enhancements/machine-lifecycle/acceptance-tests.md)
and the [coverage inventory](../../test/acceptance/coverage.md).

## Binaries

Every binary is a `cmd/` directory, and images are built from `build/`. Tags
are listed under [published artifacts](../../config/README.md#published-artifacts).

| Binary | What it does | Runs on | Image | Runbook |
| --- | --- | --- | --- | --- |
| `fleet-manager` | Project discovery, lifecycle handlers, custody coordinator, telemetry reconciler | Management plane | `fleet` | [Manager](../development/manager.md), [config](../../config/README.md) |
| `fleet-registration` | Admission webhooks for capacity, operations, power and Machine protection | Management plane | `fleet` | [Capacity registration](../development/inventory-capacity-registration.md) |
| `fleet-bmc-discovery` | Read-only Redfish discovery into Device status | A cluster that reaches the BMC network | `fleet` | [BMC discovery](bmc-discovery.md) |
| `fleet-device-hardware-publisher` | Optional service that re-exposes stored qualified fan and temperature readings to the owning Project; not deployed | Beside the operator metrics store | `fleet-device-hardware-publisher` | [Publisher](../enhancements/hardware-telemetry/publisher.md), [code](../../internal/devicehardwarepublisher/README.md) |
| `fleet-dhcp-sync` | Applies a site's reservation feed to Kea and reports what it applied | Beside Kea at a site | `fleet` | [Boot network](boot-network.md) |
| `fleet-simulator` | Test site with synthetic servers | Management cluster in synthetic staging, or local | `fleet` | [Test harnesses](../development/test-harnesses.md#simulator-site) |
| `fleet-multiplane` | A cell's site process; the multi-plane acceptance runner | Cell | `fleet-site-runtime` | [Site execution](site-execution.md), [multi-plane](multiplane.md) |
| `fleet-boot-https` | Serves the loader, installer and burn-in image over HTTPS and holds boot windows | Beside a cell site | `fleet-boot-https` | [Boot endpoint](boot-endpoint.md) |
| `fleet-install` | The installer inside the booted installer image | The target server, from memory | In the `fleet-boot-https` image | [HTTPS install](https-install.md) |
| `fleet-burnin` | The burn-in workload inside the burn-in image | The target server, from memory | In the `fleet-boot-https` image | [HTTPS burn-in](https-burnin.md) |
| `fleet-talos-report` | Sends the first-boot report from a Talos node | The installed Talos node | Talos extension, built by hand | [Talos installs](../enhancements/install-talos/README.md) |
| `fleet-publish-image` | Publishes an approved provider MachineImage to a consumer project | An operator's machine | None | [Machine images](../development/machine-images.md) |
| `fleet-uuid-preflight` | Prints the observed UUID a serial-only Device could be completed with | An operator's machine | None | [Imported Device UUID](../development/imported-device-uuid.md) |
| `fleet-standalone-smoke` | The smoke's phases and coordinator | A kind cluster | Built by the smoke script | [Standalone smoke](standalone-smoke.md) |

The `fleet-hardware-telemetry` image is the upstream exporter with Fleet's
overlay, built from `build/hardware-telemetry.Dockerfile`; see
[hardware telemetry deployment](../../config/hardware-telemetry/README.md). The
UI plugins are built from `build/ui-plugin.Dockerfile` as
`fleet-provider-ui-plugin` and `fleet-consumer-ui-plugin`.
