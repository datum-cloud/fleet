# Source review

> This page is provenance. It records the source review behind the [machine
> lifecycle enhancement](../../enhancements/machine-lifecycle/README.md), which
> describes the current model.

Supporting evidence for that enhancement.

## Reviewed sources

The review checked these source revisions on 2026-10-27. Source behavior does not
establish which versions Datum deploys.

- **`milo-os/milo`:** `cd469ff4235c0847d9863a132bdb58f3ff8d3845`
- **`milo-os/ipam`:** `ed3f54151a3f0a08014caec150567ed1012007f2`
- **`milo-os/service-catalog`:** `de3cc40518254f832ad4db4aa104e37bf4ddfe2c`
- **`datum-cloud/network-services-operator`:** `d7fdc43f852450c447d4b7bb44b564c970582b1a`

The catalog provisioner's ownership check postdates the imported publication
proposal. This enhancement uses that newer behavior and retains Fleet's separate
provenance and source-use checks. The provider comparison uses public provider API documentation reviewed on the
same date; it does not verify live catalogs or adapter behavior.

The networking source distinguishes consumer Networks and NetworkInterfaces
from Galactic VPC backing resources. Its current Network admission permits new
IPv6-only networks; address-family fields alone do not establish support. The
interface schema reviewed here is not an existing networking API.

## Milo integration evidence

Milo routes project requests through:

```text
/apis/resourcemanager.miloapis.com/v1alpha1/projects/{project-name}/control-plane
```

The [project filter][milo-routing] supplies authenticated parent context:

```text
iam.miloapis.com/parent-api-group=resourcemanager.miloapis.com
iam.miloapis.com/parent-type=Project
iam.miloapis.com/parent-name={project-name}
```

The [multicluster provider][milo-multicluster] indexes clients by project name and
can disengage unready projects. Fleet therefore checks root Project UID and
control-plane lifetime separately. These checks remain part of the
[tenancy contract](../../enhancements/machine-lifecycle/README.md#milo-project-integration).

## Provider comparison

Public APIs of dedicated-server providers inform the proposed provider boundary.
The review used two anonymous examples, provider A and provider B:

- **Provider A:** Order options depend on location and server model. Its creation
  call combines supported RAM, drive models and slots, uplinks, and OS inputs. An
  adapter must validate combinations and retain concrete IDs; a portable profile
  cannot encode arbitrary combinations as supported merely because each numeric
  minimum fits.
- **Provider B:** The API distinguishes available dedicated devices, buying and
  deploying a device, and deploying an existing server. This fits separate supply
  and installation responsibilities. Its endpoint descriptions do not establish
  support for every custom hardware combination.

These public API shapes inform proposed adapters; they do not demonstrate
Fleet's fencing, retry, or cleanup guarantees. Each adapter needs qualification.
The implementation only matches existing supply. Neither profile validation nor
an unbound Machine authorizes procurement. Future acquisition needs explicit
purchasing authority, limits, and cancellation obligations. Consumer release
follows the retained cleaning contract and keeps the asset; it does not cancel a
supplier subscription or dispose of hardware.

[milo-routing]: https://github.com/milo-os/milo/blob/cd469ff4235c0847d9863a132bdb58f3ff8d3845/pkg/server/filters/projects.go

[milo-multicluster]: https://github.com/milo-os/milo/blob/cd469ff4235c0847d9863a132bdb58f3ff8d3845/pkg/multicluster-runtime/milo/provider.go
