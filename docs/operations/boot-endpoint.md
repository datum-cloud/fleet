# The boot endpoint

[Operations guide](README.md) · [HTTPS OS install](https-install.md) · [Burn-in](https-burnin.md) · [HTTPS boot diagnostic](https-boot-diagnostic.md)

`fleet-boot-https` is the central service that serves the installer and
burn-in loaders, kernels, initrds and configs to one server at a time, and
takes back the installer's status, the installed OS's first-boot report and
the burn-in verdict. This guide covers its flags, how it stores windows,
how to deploy and redeploy it, and how it behaves while it rolls. The site
side of an install is in [HTTPS OS install](https-install.md), and the
route-level contract is in the [HTTPS install
contract](../development/https-install-contract.md).

`fleet-boot-https` takes no source address. It refuses to start with `-allow`
or `-evidence-allow`.

| Flag | Variable | Content |
| --- | --- | --- |
| `-boot-address` | `FLEET_BOOT_ADDRESS` | The IPv4 address firmware is armed with |
| `-max-windows` | `FLEET_BOOT_MAX_WINDOWS` | The most windows, install and burn-in together, live at once: 1 to 64, 4 by default |
| `-installer-dir` | `FLEET_BOOT_INSTALLER_DIR` | The installer files, `/boot/installer` by default. Installs are off when the default directory is absent and was not named, or when the flag is empty |
| `-burnin-dir` | `FLEET_BOOT_BURNIN_DIR` | The burn-in image, `/boot/burnin` by default. Burn-in windows are refused when the default directory is absent and was not named, or when the flag is empty. See the [burn-in contract](../development/https-burnin-contract.md) |
| `-previous-dir` | `FLEET_BOOT_PREVIOUS_DIR` | The boot files of earlier builds that the image carries, `/boot/previous` by default. The endpoint checks every file in it against the digest it is filed under and refuses to start on a mismatch. None are held when the default directory is absent and was not named, or when the flag is empty. See [the boot files of earlier builds](#the-boot-files-of-earlier-builds) |
| `-loader-digest` | `FLEET_BOOT_LOADER_DIGEST` | Optional assertion, `sha256:<hex>`. The endpoint refuses to start when it names another digest than the loader has |
| `-installer-digest` | `FLEET_BOOT_INSTALLER_DIGEST` | The same for the installer's `SHA256SUMS` |
| `-burnin-digest` | `FLEET_BOOT_BURNIN_DIGEST` | The same for the burn-in image's `SHA256SUMS` |
| `-loader` | | The loader file |
| `-root` | | The PEM root built into the loader |
| `-tls-cert`, `-tls-key` | | The serving pair, which must chain to the root and name the boot address |
| `-listen`, `-evidence-listen` | | The public boot listener and the evidence listener |
| `-evidence-token-file` | | The evidence bearer token |
| `-windows-namespace` | `FLEET_BOOT_WINDOWS_NAMESPACE` | The namespace, in the cluster the endpoint runs in, that holds the windows and their Secrets: `fleet-boot-windows` by default |
| `-image-buckets` | `FLEET_BOOT_IMAGE_BUCKETS` | Comma-separated Cloud Storage buckets the endpoint reads private OS images from. Empty by default, which refuses every window whose image is `gs://`. It needs an installer. See [private OS images](#private-os-images) |
| `-fresh-reads-per-second`, `-fresh-reads-burst` | `FLEET_BOOT_FRESH_READS_PER_SECOND`, `FLEET_BOOT_FRESH_READS_BURST` | The budget of API reads for requests on the boot port that prove they belong to a window: 10 a second and 20 at once by default. See [what a 503 means](#what-a-503-means) |
| `-probe-reads-per-second`, `-probe-reads-burst` | `FLEET_BOOT_PROBE_READS_PER_SECOND`, `FLEET_BOOT_PROBE_READS_BURST` | The smaller budget of API reads for every other request on the boot port: 2 a second and 4 at once by default |
| `-worker-reads-per-second`, `-worker-reads-burst` | `FLEET_BOOT_WORKER_READS_PER_SECOND`, `FLEET_BOOT_WORKER_READS_BURST` | The budget of API reads for requests that carry the evidence bearer token: 10 a second and 20 at once by default. Nothing on the boot port can spend it |
| `-api-timeout` | `FLEET_BOOT_API_TIMEOUT` | How long one request to the cluster's API may take before the endpoint gives it up and answers 503: 3 seconds by default, at most 30 |
| `-load-timeout` | `FLEET_BOOT_LOAD_TIMEOUT` | The longest one try at loading every window may take: 2 minutes by default, 10 seconds to 30 minutes. See [redeploying the endpoint](#redeploying-the-endpoint) |
| `-health-file`, `-health-interval` | | The endpoint's health, for the readiness and liveness probes |
| `-shutdown-delay` | `FLEET_BOOT_SHUTDOWN_DELAY` | How long a stopping endpoint, already unready, keeps accepting and serving requests: 75 seconds by default, at most 10 minutes |
| `-shutdown-timeout` | `FLEET_BOOT_SHUTDOWN_TIMEOUT` | How long the requests in flight then get to finish: 2 minutes by default, at most 20. The Pod's termination grace period must cover both; see [redeploying the endpoint](#redeploying-the-endpoint) |

Each variable is the default of its flag. An unset or empty variable leaves
the flag's own default, and a flag on the command line wins over its
variable. A malformed value refuses the start and names what set it, such as
`FLEET_BOOT_MAX_WINDOWS must be 1 to 64`. A duration is written as Go
writes one, such as `90s` or `1m15s`. A directory named by a variable
counts as named: it must be absolute and hold its image, and a start it
stops says which setting named it, such as `FLEET_BOOT_INSTALLER_DIR names
/boot/installer: httpsboot: the installer SHA256SUMS is unreadable`.

The endpoint is told no digest. It hashes the loader, and the `SHA256SUMS`
of the installer and of the burn-in image, checks every file against the
`SHA256SUMS` that lists it, and names the three digests in its `serving`
event:

```json
{"bootAddress":"203.0.113.10","burnInSHA256SUMS":"sha256:<hex>","event":"serving","installerSHA256SUMS":"sha256:<hex>","instance":"<id>","loaderSHA256":"sha256:<hex>","maxWindows":"4","notAfter":"2027-03-01T00:00:00Z","rootSHA256":"<hex>","windowsNamespace":"fleet-boot-windows"}
```

A directory that is named, or whose digest is asserted, must hold its
image: the endpoint refuses to start otherwise.

The public port answers any address. The loader is public, and a source with
no window gets 404 on every install route. The site worker may use either
listener: the evidence and window routes are served on both, behind the
bearer token.

What protects an install, now that no address is configured:

- **The window.** Install routes answer only while a staff installation's
  window is open: one per Device, at most `-max-windows` live, a 20 minute
  fetch window, and no two live windows share a MAC.
- **The boot secret.** The endpoint mints 128 random bits for each window
  and returns them to the worker, which arms the BMC with the window's own
  loader URL:

  ```text
  https://<boot address>/b/<boot secret>.efi
  ```

  Fetching that URL is the only request that pins a window to a source
  address. The secret is never logged; the journal, the result evidence and
  the BMC audit show the URL with `[redacted]` in its place, plus the
  secret's SHA-256.
  A worker that does not ask for the short form gets 256 bits and the older
  `/boot/v1/b/<boot secret>/ipxe.efi` URL, which the endpoint also serves; see
  [the boot secret](../development/https-install-contract.md#the-boot-secret).
- **The pin.** Every later request for the window, and the first-boot
  report, must come from the pinned address. Anything else is answered 404,
  as an unknown path is. The pinned address is in the window status, the
  endpoint's `window-pinned` event and the result's `firstBoot.from`.
- **The MAC list and the capability.** The next script is served only to
  the pinned source, for a MAC the window names. It carries a 256-bit
  capability, and the kernel, the initrd, the config and the installer
  status need it.
- **The config's holder.** The config carries the report token. It is
  served only to a request that presents the capability from the pinned
  address. That holder is served it again until the installer posts its
  first status, so an answer lost on the way costs one more fetch and not
  the install. From the first status on the config answers 410 and its
  plaintext is dropped.
- **The report token.** The first-boot report must carry the token the
  config delivered, compared in constant time.
- **The installer's system-UUID check.** The installer writes nothing unless
  the machine's DMI UUID is the admitted one.
- **The evidence bearer token.** Opening, reading and closing windows needs
  it. A request without it gets 401 whether or not the window exists.
- **The pinned installer and loader digests**, and TLS to a certificate
  that chains to the root built into the loader.

A caller on the internet who knows a boot MAC, and does not hold the boot
secret, gets 404 on every install route, pins nothing, receives no
capability, config or report token, and cannot stop the real server's
install. The [contract](../development/https-install-contract.md#what-a-caller-without-the-secret-can-do)
has the full account.

**Nothing in front of the boot port may rewrite the client address.** The
pin is the source address the endpoint sees. Behind a load balancer or NAT
that substitutes its own address (SNAT), every caller looks like one
source: once a server pins its window, anything else arriving through that
translator is treated as the pinned server, and `firstBoot.from` on every
result names the translator instead of the server. Expose the boot port
with the client address preserved, for example a pass-through load balancer
or a Service with `externalTrafficPolicy: Local`, and check that
`firstBoot.from` on a first result is the server's own egress address.

Upgrade the endpoint and the site workers together. A worker and an
endpoint on different sides of this change refuse each other at the window
step with "the install window was requested and its outcome is unknown",
before anything is sent to a BMC.

## Boot windows in the API

The endpoint keeps each window as an object in the API of the cluster it
runs in. A window
outlives the process that opened it, and every endpoint process serves every
open window.

- The `BootWindow` kind in `boot.fleet.datumapis.com/v1alpha1`. A window is
  namespaced and is named by the window key.
- The window store (`internal/httpsboot/apistore`) keeps each window as one
  `BootWindow` and the window's plaintext values in one Secret beside it.
  Each process follows both kinds with a watch and decides from what it has
  loaded. It writes a change only if the window has not changed since it
  read it, so two processes never both take a config or both accept a
  first report.
- The component `config/components/boot-windows`, which `config/boot-https`
  includes: the CRD, the window namespace, the `fleet-boot-https`
  ServiceAccount, a Role and RoleBinding in the window namespace, an
  admission policy that refuses a create or an update of a window, or of
  its status, from any other username, and refuses every update of a window
  that is not an update of its status, and an admission policy that refuses
  every Secret in the window namespace that is not a window's, written by
  the endpoint.

The endpoint has no other store. Its unit tests and the worker's use a store
in memory with the same rules; the binary does not.

Tested: the store against an API server, with the suite the in-memory store
passes, and installs driven through two running endpoint processes with
their real listeners. The process that opened the window stops before or
after the loader fetch and the other serves the rest. A replica that is
told to stop serves a window while it is unready. A kernel download cut by
a stopping replica is fetched again by the rendered script from the other
one. An open is repeated and made across two replicas with different
installers. Writes whose answers are lost, an API server that does not
answer, and a process whose cache is behind are each tested against the
handlers. Not run: the lab acceptance suites since this change, a rollout
on real hardware, and a rollout behind a real load balancer, so the 75
second delay is a default and not a measurement.

### Namespaces and access

Windows and their Secrets live in one namespace kept for them,
`fleet-boot-windows` in the component, which also creates it. It is not the
namespace that holds the endpoint's serving certificate and tokens. The
endpoint's Role grants every verb it lists on every Secret in that
namespace, because RBAC cannot limit a create or a list by name, so an
admission policy keeps every other Secret out of it; see
[Secrets in the window namespace](#secrets-in-the-window-namespace). The
endpoint is told the namespace by `-windows-namespace`. An environment that
moves it patches the variable, the Namespace, the Role and the RoleBinding
together, and keeps the Namespace's label.

The ServiceAccount stays in the endpoint's namespace. Its Role and
RoleBinding are in the window namespace and nowhere else, so the endpoint's
API credential reaches the Secrets of its windows and no Secret beside the
endpoint. The Role allows:

| Resource | Verbs | Why |
| --- | --- | --- |
| `bootwindows` | get, list, watch, create, delete | The spec never changes, so there is no update. Get and list are also the direct reads that confirm what the cache does not show |
| `bootwindows/status` | update | Every change after the open |
| `secrets` | get, list, watch, create, update, delete | One Secret per window: written at the open, updated to drop a value, deleted with its window |

The environment creates both namespaces. An overlay must not set one
namespace for the whole component, which would put the windows' Secrets
beside the endpoint's own.

The window policy leaves deletion to RBAC, so garbage collection and
namespace cleanup are not blocked. For the same reason it lets through an
update of a window that is already being deleted when the update changes
none of its spec, status, labels or annotations: that is how the garbage
collector removes the finalizer of a foreground or orphan delete. Both
policies name the ServiceAccount's namespace literally, so an overlay that
moves the ServiceAccount must change both. Neither names the window
namespace.

The policy also refuses every update of a window that is not an update of
its status, from every caller, the endpoint included. So a label, an
annotation or a finalizer cannot be added to a window after its create.
The store depends on this: it reads the order two windows were created in
from their resourceVersions, and a window that has no status must still
have the resourceVersion its create returned. To hold a window's delete
open with a finalizer, set it in the create.

### Secrets in the window namespace

The endpoint's API credential can read, change and delete every Secret in
the window namespace, so a second admission policy admits no Secret there
but a window's. It applies to every namespace that carries the label
`boot.fleet.datumapis.com/window-store: "true"`, which the component's
Namespace does. In such a namespace a Secret is created or updated only:

- by the endpoint's username: every other caller is refused, a cluster
  administrator included; and
- as the Secret the store writes for a window: of type `Opaque`, named
  `boot-window-` and a window key, annotated with the SHA-256 of the
  window's boot secret, and owned by the `BootWindow` of that key and by
  nothing else.

So the credential reaches the plaintext of windows and no other Secret. A
Secret put in the namespace before the policy was applied stays readable
with the credential until it is removed; the policy refuses its next
update. An environment that removes the label from the Namespace removes
the guard.

The policy leaves deletion to RBAC: the endpoint deletes a Secret with its
window, and garbage collection and namespace cleanup delete under their own
identities. It lets through an update of a Secret that is already being
deleted when the update changes none of its type, data, labels,
annotations or owner, which is how the garbage collector ends a foreground
delete. It does not let the garbage collector take a Secret from its
window, so a window deleted with the orphan propagation policy stays in
deletion until its Secret is deleted.

### The window object

`spec` is what the open records. The API server refuses any change to it.

| Field | Content |
| --- | --- |
| `purpose` | `Install` or `BurnIn` |
| `deviceRef` | The Device as `{apiGroup, kind, namespace, name}`. It holds no object UID |
| `operation`, `fence` | The site's key for the admitted operation, and its fence |
| `macs` | One to eight boot NIC MACs, lowercase colon form |
| `loaderDigest` | `sha256:<hex>` of the loader the worker asked for. The window's loader address serves it from a replica that holds it; see [the loader a window is served](#the-loader-a-window-is-served) |
| `bootRootSHA256`, `bootAddress` | The boot root, as the lowercase hex SHA-256 of its PEM, and the boot address the opening replica was built for. Only a replica built for both answers the window's loader address |
| `imageDigest` | `sha256:<hex>` of the boot image the window serves: the installer for an install window, the burn-in image for a burn-in window |
| `openedAt`, `fetchExpires`, `reportExpires` | When the window opened, and when its fetches and its report end |
| `requireDiskBoot` | Whether the report waits for a confirmed disk boot. Never set on a burn-in window |
| `requestDigest` | `sha256:<hex>` of the open request, so a repeated open is answered only for the same request |
| `bootSecretSHA256`, `capabilitySHA256`, `reportTokenSHA256` | Lowercase hex SHA-256 of the three values. The values themselves are never in the object |

`status` is a subresource and holds what changes after the open. Once a
status is written, the API server refuses an update that removes it, and
refuses a change that takes back what the table calls settled.

| Field | Content |
| --- | --- |
| `secretWritten` | Set by the write that ends the open, after the window was admitted and its Secret written. Once set it stays set. A window without it serves nothing |
| `source` | The address the window is pinned to. Once set it cannot change |
| `served` | Which of the loader, script, kernel, initrd and config were delivered completely. A flag that is set stays set. `served.loaderDigest` is the loader that was last delivered completely, which is not `spec.loaderDigest` when a replica without that loader served its own |
| `configTaken` | The config was handed out to the window's pinned source. Once set it stays set. The same source is served it again until `installer` or `burnIn` shows a first status |
| `installer` | The last state the installer posted (`Started`, `Written` or `Failed`), its code and the bootstrap digest it wrote. Absent until the installer posts, and never removed. `Written` and `Failed` are final: a status that holds one cannot change |
| `burnIn` | The burn-in state and code, when the run started, the last heartbeat, and the accepted verdict with its arrival time and source. The state goes from `Started` to `Running` to `Failed` and never back, `Failed` keeps its code, and the run start, the verdict, its arrival time and its source cannot change once set |
| `reportPhase` | Set only on a window that requires a disk boot: `AwaitingDiskBoot`, then `DiskBootObserved` once the worker confirmed the disk boot. It never goes backwards |
| `report` | The first install report accepted, without its token. Once set it cannot change |
| `duplicates`, `rejected` | Counters that never decrease. `rejected` stops at 16; `duplicates` has no limit |
| `closed`, `closedAt` | Set together. A closed window stays closed and its closing time cannot change |

The installer's status records no time. A burn-in's times are kept, because
the worker reads its heartbeat.

A create stores no status. The open ends with one status write that sets
`secretWritten`, and until then the window has none. A reader must treat a
window whose `spec.requireDiskBoot` is set and whose `reportPhase` is empty
as `AwaitingDiskBoot`, never as free to report. The store does. In the same
way an installer that has posted nothing and a burn-in nothing has reached
are left out of the status, never written as empty values.

The store maps the lowercase values the endpoint's window API uses, such as
`written` and `awaiting-disk-boot`, to the kind's names and back. The
window API is unchanged. A counter past what its field holds is stored at
the limit, so it never fails the write that carries it.

The object's times hold whole seconds. The two expiries are rounded up and
every other time is cut down, so a window read back from the API ends up to
a second later than the worker asked for and never earlier, and never ends
in the second it opened in.

These rules guard against a bug in the endpoint, not against the endpoint.
The endpoint may delete a window and create it again under the same name,
which starts from an empty status.

### The window's Secret

The boot secret, the capability and the rendered config, which carries the
report token, are in a Secret named `boot-window-<window key>` in the
window namespace. The window owns it, so the garbage collector removes a
Secret whose window is gone. An annotation holds the SHA-256 of the
window's boot secret. That ties the Secret to one open: a Secret an earlier
window left under the same key is never read as the new window's, and a
late drop or delete meant for the earlier window does not touch the new
one.

A value is removed from the Secret when the endpoint drops it: the config
once the installer or the burn-in image has posted its first status, the
boot secret and the config when the fetch ends, and everything when the
window closes or expires. The Secret itself stays,
empty after its last value, until its window is deleted. A drop of what is
already gone makes no request.

That is how a dropped value is told from one that is not there yet. A key
the Secret no longer has was dropped. A window that has no `secretWritten`,
or whose Secret is missing, is not a window whose values were dropped: the
store answers that it cannot answer, and the routes answer 503. The repeat
of an open is never answered 200 without the boot secret: it is answered
503 while the first open has not finished, and 409 once the fetch has ended
and the boot secret is dropped. Do not delete a window's Secret by hand:
its window then answers 503 on every route that needs a value, until the
window is closed or deleted.

A close is recorded on the window before its values are dropped. If the
drop fails, the close is answered 503 and the window stays closed; the
repeat of the close, or any later request to the endpoint, finishes the
drop.

### Several processes

Each process reads from its own cache, which a watch keeps current, and
writes straight to the API server. A read the cache answers costs no
request and may be a moment behind another process's write.

- Every change is a write that names the version of the window it was
  decided from. The API server refuses it when the window has changed, and
  the process then reads the window again and decides again. After eight
  lost writes it decides from a read of the API server made after the
  request arrived, and gives up after eight more, or when the request
  ends. It then answers 503 having changed nothing.
- Every request the endpoint makes of the API server is given up after
  `-api-timeout`, 3 seconds by default, and the route then answers 503. The
  watches are not bounded by it. So an API server that accepts a connection
  and does not answer costs a request 3 seconds, well inside the 60 second
  write timeout of the worker's routes and the time the script and the
  installer allow one try.
- A write whose answer is lost may have landed. The endpoint does not
  guess. The config's take is decided again from a read made after the
  failure, so a take that landed is served to its holder. The write that
  ends an open is checked the same way: when the read shows this open's
  window finished and its Secret in place, the open is answered with the
  window. When the read fails too, the open is answered 503 and nothing is
  removed: the repeat of the open is answered with the window if it
  finished, and the 30 second rule below removes it if it did not.
- A process never reads behind its own writes, and waits for nothing to be
  so. It keeps the API server's answer to each of its writes and direct
  reads beside its cache, and answers from that until the cache shows the
  same state or a later one. That a window it deleted is gone stays its
  answer until its cache has both added and dropped that window: a cache
  that adds the window after the delete does not bring it back, so a
  window that gave way at its open never holds a Device or a slot again.
- A process serves a request from what it holds, and never refuses one
  from it. The one answer it does not give from what it holds is a config
  served a second time, which waits for the same read. Before a route
  answers 404 or 410, or refuses in any way other than 503, it decides
  again from a read of every window that the process started after the
  request arrived. That covers a process that holds no
  window for a key, a boot secret, a capability, a Device or a MAC, and one
  that holds the window in an older state: not yet pinned, its config not
  yet taken, its installer's last status or the disk boot not yet recorded.
  So a booting server is never told 404 or 410 because the process that
  answered had not yet heard what another process wrote, and a config
  whose installer already posted a status to another process is answered
  410, not 404.
- A read made before the request arrived never backs a refusal, however
  recent it is. Requests that arrive together share a read: one read runs
  at a time, and a request that arrives while it runs waits for the next
  one, which every request waiting then shares.
- The reads are bounded, so requests for keys that do not exist cannot
  load the API server, and they are bounded apart, so nobody can use up
  the reads someone else needs. There are three budgets:

  | Budget | Who draws on it | Default |
  | --- | --- | --- |
  | Worker | A request that carries the evidence bearer token | 10 a second, 20 at once |
  | Window | A request on the boot port that presents the boot secret or the capability of a window, or that names a MAC from the address the window is pinned to | 10 a second, 20 at once |
  | Guess | Every other request on the boot port | 2 a second, 4 at once |

  What puts a request in the window budget is something a stranger cannot
  produce: a boot secret, or the address a window is already pinned to.
  A MAC is not such a thing. A request that names a held window's MAC from
  any other address is a guess, and so is one for a window key. The
  process decides this from the windows it holds, so a script request from
  the pinned address that reaches a process which has not yet heard of the
  pin is a guess too: it is answered 503 when the guesses are spent, and
  the loader asks again.
- A request that would need a read past its budget is answered 503, never
  404. So is one whose read fails or times out.
- Only refusals pay for a read. A request the process can serve from what
  it holds costs none, and what it serves may be a moment old: the status
  the worker reads, or a file served to the pinned source just after
  another process closed the window. The worker allows for this where it
  matters: the read that checks a close it just made is repeated before
  the install is failed for a window that still reads as open.
- The record of a file that was delivered is written after the answer, over
  the window the request was answered from, and over a fresh read when
  that write loses.
- Before the store answers for a window whose Secret the cache does not
  show, it reads that Secret, and answers 503 when the read fails. One
  such read answers for a second. A Secret only ever loses values, and a
  Secret that is not there is answered 503, so the reuse can hand out a
  value that was just dropped and never an empty one.
- What a process learned directly answers for two seconds. If the cache is
  still behind it after that, the process reads the API server again
  rather than trust either.
- Until a process has loaded its cache it knows nothing, so the store
  answers that it has not loaded and the routes answer 503. A window is
  never answered as missing because the process has not looked yet. The
  store reports whether it has loaded, for a readiness check.
- The API server keeps one window per key. It cannot keep one live window
  per Device and per MAC, or bound the number of live windows, because
  those rules span objects. So an open writes its window, reads every
  window from the API server, and gives way to each live one that came
  first: it deletes its own window and answers that the Device or a MAC is
  held, or that there is no room.
- Which window came first is the order the API server committed the
  creates in. A window with a status was admitted earlier. A window
  without one has the resourceVersion its create returned, because the
  admission policy lets nothing but a status write change a window, so the
  lower resourceVersion was created first. An open reads the windows after
  its own write, so the later of two opens always finds the earlier one
  and gives way, and the earlier never gives way to the later. Of two
  opens racing for one Device, exactly one is admitted.
- The Secret is written only for an admitted window, and the open ends
  with the status write that sets `secretWritten`. A window that gave way,
  or one a process left behind by stopping in the middle of an open, has
  no `secretWritten` and serves nothing: the repeat of its open, and a
  close of it, are answered 503. The store removes such a window once it
  is 30 seconds old, with its Secret if one was written, so it holds its
  key, its Device and a slot for that long and no longer. Each process
  does this when its watch shows the window and again when the 30 seconds
  are over; there is no periodic scan. The removal and the write that ends
  an open both name the version the window was created at, so exactly one
  of them lands: an open slower than 30 seconds fails with a 503 rather
  than answering for a window that is gone.
- A window that is being deleted is gone to every reader. An open under
  its key is refused by the API server while the object is still there, and
  is answered 503 after that one write rather than tried again.
- A window the store cannot read, for example one whose status holds a
  value this version does not know, is left out of every lookup and logged
  once. It is answered 503 when asked for by its key, and it still holds
  its Device, its MACs and a slot. The other windows are not affected.
- Whether a config is spent (410) is decided by the write that takes it,
  or by a read made after the request arrived, never by a read made before
  either. It is spent once the installer or the burn-in image has posted a
  status. Until then the holder of the capability at the pinned address is
  served it again, and only on a read made after the request arrived: a
  process that has not yet seen the first status must not hand the config
  out again from what it holds.

A window records the digests of the loader and of the boot image it was
opened for. A process serves the window those files and no others: its
loader, next script, kernel, initrd and config all come from the files with
the recorded digests, whether they are the process's own or ones its image
carries from an earlier build. A process that does not hold a recorded
digest answers 503 for the request that needs it, so a server never boots a
loader or an installer its window does not name. It still answers the
repeat of the open, and takes the window's statuses, its confirmation, its
report and its close, which need no file. See
[a rollout to another image](#a-rollout-to-another-image).

The kind records no endpoint instance, and the endpoint reports none in a
window's status. The worker tells the window it opened from another by the
digest of the window's boot secret, which it names when it confirms a disk
boot or closes the window.

## Private OS images

An installation whose `os` download is `gs://<bucket>/<object>@sha256:<hex>`
gets its image from the boot endpoint, never from the bucket directly. The
endpoint reads the object with its own workload identity and streams it to
the server that holds the window. The
[contract](../development/https-install-contract.md#private-os-images)
records the rules and why this design was chosen over signed URLs.

What the endpoint serves, and to whom:

- the window's image URL answers only the source the window is pinned to,
  with the window's capability, after its config was taken, and until the
  installer posts `written` or `failed`, the window closes or its report
  expiry passes;
- every other request for it answers 404 and reads nothing from the
  bucket;
- the installer verifies the image's SHA-256 against the pinned digest
  before it writes any disk, as it does for a public image.

What an environment must provide before a worker sends a `gs://` image:

| What | Detail |
| --- | --- |
| A private bucket | Uniform bucket-level access, public access prevention enforced, no `allUsers` or `allAuthenticatedUsers` binding |
| A Google service account for the endpoint | `roles/storage.objectViewer` on that bucket only |
| Workload identity | The endpoint's Kubernetes service account in `fleet-boot-https` bound to that Google service account with `roles/iam.workloadIdentityUser`, and the `iam.gke.io/gcp-service-account` annotation on it. The endpoint asks the GKE metadata server for its token |
| Egress | The endpoint Pods reach `storage.googleapis.com:443` and the metadata server |
| `FLEET_BOOT_IMAGE_BUCKETS` | The bucket's name, patched onto the Deployment |
| The CRDs | The `BootWindow` CRD that carries `spec.osImage` and the Metal CRD that admits a `gs://` `osReference`, applied before the endpoint rolls |
| The images | Each object uploaded under a name of `[A-Za-z0-9._-]` segments, and the installation's digest taken from the uploaded bytes |

What goes wrong, and where it shows:

| Symptom | Cause |
| --- | --- |
| The open is refused with 400 `the endpoint reads no private image store that holds the window's image` | `FLEET_BOOT_IMAGE_BUCKETS` is empty or does not name the bucket |
| The installer fails `image-http-status` after its retries, and the endpoint logs `image-store-failed` with a `status` | The bucket refused the read: 403 is IAM or workload identity, 404 a missing object |
| The installer fails `image-http-status` and `image-store-failed` has no `status` | No token from the metadata server, or no route to Cloud Storage |
| The installer fails `image-digest-mismatch` | The object is not the bytes the digest was taken from |
| The open is refused with 500 `the window store dropped the window's OS image location` | The `BootWindow` CRD predates `spec.osImage`. The endpoint deleted the window; apply the CRD and the worker's next open succeeds |
| The endpoint logs `image-stream-busy` | A second request for the window's image reached a replica already streaming it. The installer's resume after a cut can meet the old stream before it ends, and is answered on its next attempt |

The image passes through the endpoint once per install, plus any resumes:
up to `FLEET_BOOT_MAX_WINDOWS` images at once, one per window on each
replica.

### A restart in the middle of an image

The endpoint does not wait for image streams beyond its existing shutdown
budget. A replica told to stop keeps serving for `FLEET_BOOT_SHUTDOWN_DELAY`
(75 seconds), then gives requests in flight `FLEET_BOOT_SHUTDOWN_TIMEOUT`
(2 minutes), and then cuts what is left. A stream in flight when the stop
arrives has 3 minutes 15 seconds to finish. A whole 4.45 GB image takes
about 45 seconds at 100 MB/s and about 4 minutes at 20 MB/s.

What a cut costs the installer:

1. It sees the body end early, or nothing for 60 seconds, and waits 2
   seconds.
2. It asks again from the byte it reached, with `Range` and `If-Range`.
   The bundle's rolling update has another replica ready before the old
   one stops, so the request reaches it and resumes.
3. The cut uses one of the 8 image requests the download may make, and
   the time spent counts against the download's 30-minute budget, which
   does not grow.

If no replica answers, as with an environment that runs one replica or
replaces replicas all at once, each request fails at once and the pauses
between the 8 requests are 2, 4, 8, 16, 30, 30 and 30 seconds: 2 minutes
in all. A replacement that is not ready within about 2 minutes, and a
replica reading its boot files from a cold disk can take up to 5, fails
the install with `image-body-cut-*-quarter` or `image-connect-failed`. The
worker then fails the operation and the install can be run again.

## Deploying the endpoint

The bundle path `boot-https` (`config/boot-https`) is the endpoint's
workload: one Deployment in the namespace `fleet-boot-https`. The publish
run stamps its image by tag and digest. The Deployment passes no argument.
It sets every `FLEET_BOOT_` variable in the table above on the container,
each at the endpoint's default, so an environment changes a setting with a
patch that names the variable:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: fleet-boot-https
  namespace: fleet-boot-https
spec:
  template:
    spec:
      containers:
        - name: fleet-boot-https
          env:
            - name: FLEET_BOOT_MAX_WINDOWS
              value: "1"
```

The Deployment names both image directories, so an image that lacks the
installer or the burn-in image refuses to start, where the endpoint would
otherwise start, report Ready and serve only the loader. It asserts no
digest.

The bundle carries the workload and nothing that names an environment. The
environment supplies the rest:

| The environment supplies | Content |
| --- | --- |
| Namespace `fleet-boot-https` | Created before the bundle path is applied. The bundle creates the window namespace, `fleet-boot-windows`, itself |
| ConfigMap `fleet-boot-https`, key `boot-address` | The IPv4 address firmware is armed with |
| Secret `fleet-boot-https-serving`, keys `tls.crt` and `tls.key` | A leaf for the boot address that chains to the boot root the image was built with |
| Secret `fleet-boot-https-evidence-token`, key `token` | The bearer token site workers present |
| A load balancer in front of port `boot` | It must keep the client address, see above, and spread new connections over the ready replicas |
| A Service that sends only to ready Pods | The default. See [redeploying the endpoint](#redeploying-the-endpoint) |
| At least two nodes the endpoint can be scheduled on | With one, both replicas share it and a node drain or loss stops the endpoint |
| NetworkPolicy, the certificate's issuer, node placement | The environment's choices. A NetworkPolicy must let the endpoint reach the cluster's API server |
| Patches to a `FLEET_BOOT_` variable such as `FLEET_BOOT_MAX_WINDOWS` | Only if the environment needs them |

[What the environment provides](#what-the-environment-provides) lists the
rest.

The Pod does not start until the ConfigMap and both Secrets exist. The
bundle also carries what the endpoint needs to keep its windows in the
cluster's API: the `BootWindow` CRD, the window namespace, the
`fleet-boot-https` ServiceAccount with its token mounted, its Role and
RoleBinding in the window namespace, the writer policy, and a
PodDisruptionBudget. The Deployment runs two replicas. Applying the bundle
needs the right to create a CRD, a Namespace and an admission policy.
`hack/validate-boot-https-render.sh` checks the render.

## Redeploying the endpoint

A rollout of the endpoint does not interrupt an install or a burn-in. An
install whose [private image](#private-os-images) is being streamed may
have that stream cut, and resumes it from another replica: see
[a restart in the middle of an image](#a-restart-in-the-middle-of-an-image). The
windows are objects in the cluster's API, every replica serves every open
window, and the Deployment replaces its replicas one at a time:

| In the bundle | Why |
| --- | --- |
| Two replicas, spread over nodes when the cluster has more than one | One serves while the other is replaced or its node is lost |
| `RollingUpdate` with `maxUnavailable: 0` and `maxSurge: 1` | A new replica is ready before an old one is told to stop |
| A readiness probe that passes only once the replica has loaded every window | A replica takes no traffic before it can answer for the open windows |
| `minReadySeconds: 10` | The Service has started sending to the new replica before the next old one goes |
| A PodDisruptionBudget with `minAvailable: 1` | A node drain evicts one replica at a time |
| `terminationGracePeriodSeconds: 210` | A stopping replica's 75 second delay and 2 minutes for requests in flight, with 15 seconds to spare |

A replica that is told to stop waits for no window. It does three things in
order:

1. It turns unready at once, so the Service and the load balancer start
   taking it out.
2. It keeps accepting connections and serving every request for
   `-shutdown-delay`, 75 seconds by default. A load balancer that sends to
   Pods directly goes on opening connections to a Pod for some time after
   the Pod turned unready, and a connection refused in that time is a
   server's request that failed. Serving them is safe, because the windows
   are in the API and a stopping replica answers for them as any other
   does. Set the delay to at least the time the load balancer in front of
   the boot port takes to stop sending to a Pod that turned unready.
3. It stops accepting, lets the requests in flight finish for up to
   `-shutdown-timeout`, 2 minutes by default, and exits. Most requests end
   in well under a second. The time is for a kernel or an initrd that is
   being downloaded.

It logs:

```json
{"event":"stopping","delay":"1m15s","timeout":"2m0s"}
```

and `requests-cut` if a request was still in flight after the timeout. A
kernel or initrd download that is cut is fetched again by the script, on a
new connection that reaches the other replica.

`terminationGracePeriodSeconds` must be more than the two together, or the
kubelet kills the replica in the middle of step 3. The bundle sets 210 for
75 and 120. An environment that changes either variable patches the grace
period to their sum plus at least 15 seconds;
`hack/validate-boot-https-render.sh` refuses a render where it is not. A
rollout takes at least the delay for each replica, so about three minutes
for the two.

A replica logs `windows-loaded` when it has loaded the windows and turns
ready. It turns ready only with every window and every Secret loaded, never
with part of them.

Each try at that load has a limit, so an API server that accepts the request
and never finishes the answer does not hold the replica unready for minutes.
The first try gets 10 seconds, and each try that runs into its limit doubles
the next one's, up to `-load-timeout`. Raise it when the log shows tries that
reach the last limit and the API server is only slow. A failed try logs `the
windows could not be loaded from the API server and are asked for again`, with
the kind, the attempt, its limit, how long the load has taken and the reason,
and the load that then succeeds logs `loaded from the API server after failed
attempts`. A replica that stays unready and repeats the first line cannot load
its windows: the reason says whether the API server is slow, away or refuses.
A replica tries for as long as it runs and never exits because of it, since a
restart would make the same requests and, with the API server away, put every
replica in a crash loop whose back-off delays recovery by up to five minutes
after the API server is back.

The liveness probe checks only that the process still writes its health
file. It does not depend on the API server: when the API server is away the
replica answers 503, and a restart would not help. It gives a replica 30
seconds.

A starting replica writes the file only after it read every boot file in
its image and checked each against its digest, about 590 MB for three
generations. That took under half a second where it was measured, with
the image already read once. From a cold disk it is as slow as the disk:
two minutes at 5 MB a second. So a startup probe holds the liveness probe
back until the first write, for at most five minutes, and a replica on a
slow node is not restarted while it is still reading.

### What a 503 means

A replica answers 503 when it cannot be sure of the answer. It never answers
404 or 410, and never serves a window, from state it knows may be behind.
The cases:

- it has not loaded the windows yet, or the API server does not answer
  within `-api-timeout`;
- it would refuse the request, and the read of the API that a refusal must
  rest on failed or was over its budget. The budgets are in
  [several processes](#several-processes): the worker's requests, the
  requests that prove they belong to a window, and everything else each
  have their own, so a source that guesses cannot use up the reads an
  install or the worker needs;
- a write's answer was lost and the read that would show whether it landed
  failed too;
- the window names a loader or a boot image this replica does not hold, or
  the worker asks this replica to open a window for one it does not hold.
  The second carries the header `Fleet-Refusal` and closes the connection,
  so the worker's next try is balanced again.

Everything that talks to the endpoint asks again after a 503 or a
connection that was refused, reset or timed out:

| Caller | Retries |
| --- | --- |
| Firmware, for the loader | None: firmware asks once. So the loader address of a window always answers with a loader; see [the loader a window is served](#the-loader-a-window-is-served) |
| Firmware's loader, for the next script | 40 tries, 10 seconds each at most, with pauses of 1, 2, 3 and 4 seconds and then 5 seconds: 3 minutes 5 seconds of pauses, and at most 9 minutes 45 seconds with every try at its limit |
| The next script, for the kernel and the initrd | 40 tries for each file in one run of the script, with the same pauses: 3 minutes 5 seconds of pauses for a file, plus the time each try takes, at most 2 minutes for the kernel and 15 for the initrd. A script that gives up exits, and the loader fetches and runs the script again, up to its 40 tries. The fetch window bounds all of it: 20 minutes after the open every file is answered 404 |
| The installer and the burn-in image, for their config | 40 tries with the same pauses, 3 minutes 5 seconds of pauses, also when the answer was cut part way. One try takes at most 2 minutes. Then the documented failure code |
| The installer and the burn-in image, for their statuses | Several tries with a pause, then the documented failure code. A status needs no boot file, so every replica of any build takes it, and a rollout refuses none |
| The installed system's first-boot report | Until the report window ends. A report that arrives before the worker confirmed the disk boot is answered 425, or 503 when the replica is unsure, and both are retried |
| The site worker | Every call it makes of the endpoint: the check that it holds the site's loader, the open, each read, the disk boot confirmation and each close. A call is sent again every 3 seconds for 45 seconds. It never takes a 503 for a missing window, and never for a call that was applied: after the wait the step ends as it does for an endpoint that cannot be reached, failed or unknown and never done. The endpoint answers the repeat of an open with the same window, and the repeat of a confirmation or a close with 204 without applying it again |

The loader, the script and the config share one schedule because they
wait for the same thing: a rollout that still has a replica in service
which does not hold a window's files. The bundle replaces one replica at a
time, so for most of a rollout one replica of each build is in service.
A 503 closes the connection and the next try is balanced again, so a try
soon reaches the replica that holds the files. Each of the three keeps
asking for 3 minutes 5 seconds of pauses alone, in case every try is sent
to the same replica.

A 503 that lasts longer means the API server is away, the endpoint's
access to the window namespace is missing, or no replica holds the
window's image.

### A rollout to another image

A rollout is built to fail no install and no burn-in in flight. It can
still fail one in the cases listed under
[what can still fail an install](#what-can-still-fail-an-install), and in
no other case this document knows of.

Each boot image holds the boot files of its own build and of the builds
published before it on the same line: three generations with the packaged
build setting, so its own and the two before. A generation is the loader,
the installer and the burn-in image of one build. The limit counts
publishes that change a boot file: a publish that changes only the
endpoint, a site worker or anything else adds no generation, and a
publish that changes one of the three files adds one. A window names its
loader and its image by digest, and every replica serves a window the
files it names:

- a new replica serves a window opened under the build before, with that
  build's loader, kernel, initrd and installer, byte for byte. The config
  is rendered by the installer contract, which does not depend on the
  image;
- a window is never served the kernel, initrd or config of another
  generation. Each of those requests is answered from the digest the
  window records, and a replica that does not hold the image answers 503
  and closes the connection, rather than send another file. The loader,
  the script and the installer each ask again for longer than a rollout
  keeps such a replica in service;
- the replicas of the old build serve their windows as before while they
  run.

So, apart from the upgrade to short loader URLs, the order in which the
endpoint and the site workers roll does not decide whether an install in
flight survives:

| During a rollout | What happens |
| --- | --- |
| A window opened before the rollout, its server not yet booted | Any replica serves it, old or new |
| A worker on the old build opens a window and reaches a new replica | The replica holds the old build's files and opens the window |
| A worker on the new build opens a window and reaches an old replica | The old replica does not hold the new files and answers 503 with `Fleet-Refusal`. The worker sends the open again until a new replica takes it, for 45 seconds |
| A worker on the new build opened its window at a new replica, and firmware's fetch of the loader reaches an old replica | An old replica from before [short loader URLs](../development/https-install-contract.md#the-boot-secret) answers 404, and the install fails at the end of its fetch window. For that one upgrade, roll every endpoint replica first and the sites after. A later old replica serves its own loader, built for the same boot root and boot address, and the window records its digest. The boot goes on. See [the loader a window is served](#the-loader-a-window-is-served) |
| The same window, and its loader, script or installer reaches the old replica for the script, the kernel, the initrd or the config | The old replica answers 503 and closes the connection. Each asks again on a new connection for 3 minutes 5 seconds of pauses, which a new replica answers |
| A worker on the new build while no new replica is ready for 45 seconds | The operation is refused before anything is sent to the server, with `the boot endpoint serves another installer than this site's build expects` or the loader's or burn-in image's form of it. Create it again once the endpoint has rolled |
| A worker on the new build while every replica runs a build from before boot images carried generations | The endpoint has no route to ask which loaders it holds and answers 404. The worker asks again for 45 seconds and then refuses the operation before anything is sent to the server, with `the boot endpoint runs an older build than this site's and cannot say which loaders it holds`. Create it again once the endpoint has rolled |

**Rolling back past short loader URLs: let running installs finish, then roll
back the sites first and the endpoint after.** An older site does not
recognise the short URL as its own, so it does not clear the one-time boot
override of an install it takes over, and later installs on that server are
refused until a person clears it. An older endpoint answers 404 for a short
URL, so an install in flight with one fails.

The last two rows are not installs in flight: nothing was sent to the
server. They are avoided by rolling the endpoint before the sites, which
the bundle order does not enforce.

### The loader a window is served

Firmware fetches the loader once and does not ask again, so a 503 there
fails the boot. A window's loader address therefore always answers with a
loader that can run the window:

- the loader the window names, when the replica holds it;
- otherwise the replica's own loader, when the replica was built for the
  boot root and the boot address the window was opened for. Every loader
  of that root and address calls the same endpoint and trusts the same
  root, and runs the same script;
- a refusal, 503, only when the replica was built for another boot root
  or boot address. Its loader would call or trust another endpoint.

The window keeps both facts. `spec.loaderDigest` is the loader the worker
asked for, with `spec.bootRootSHA256` and `spec.bootAddress`, the scope
the opening replica was built for. `status.served.loaderDigest` is the
loader that was last sent in full. The site worker reads them: a served
loader that differs from the one it named is accepted only when the
window's root and address are the worker's own, and is then written into
the operation's message, as `firmware was served the loader sha256:<hex>
in place of the sha256:<hex> this site's build named`. A window that
reports another scope ends the operation as unknown.

Firmware that asks for the loader's size first, and is answered by one
replica for the size and by another for the bytes, can be handed a loader
of another length than it was told. Whether it then boots depends on the
firmware. It needs a worker ahead of a replica, a loader that changed in
that publish, and the two requests landing on different builds.

### What can still fail an install

After the above, a rollout or a publish fails an install or a burn-in in
flight only when one of these happens:

- **More generations than the image carries.** More publishes that change
  a boot file than the image carries, three with the packaged setting so
  more than two, landed between the open of a window and the fetch of its
  config, and each was rolled out. That is at most about 20 minutes, the
  length of the fetch window. No replica then holds the window's image.
- **A scope change.** The publish line's boot root or boot address
  changed. Such a build carries nothing, and its loader is not served to
  a window of the earlier scope; see
  [the boot files of earlier builds](#the-boot-files-of-earlier-builds).
- **A new generation history.** The publish started a new history, which
  the first publish with build records did. Such a build carries nothing.
  Its endpoint still answers a window's loader fetch, and fails only a
  window whose installer or burn-in image is not the new build's own,
  once the earlier replicas are gone; see
  [the build record of a previous image](https-boot-diagnostic.md#the-build-record-of-a-previous-image).
- **A rollback past the window's build.** An older image does not hold a
  newer build's files.
- **A replica that is lost, not stopped.** A node that dies, or a replica
  that is killed without its 75 second delay and its 2 minutes for
  requests in flight, cuts the transfers it was sending. The script asks
  for a cut kernel or initrd again. Firmware does not ask for a cut
  loader again, and an image download from the mirror is the mirror's.
- **A skew longer than the retries.** All 40 tries of one step, over 3
  minutes 5 seconds of pauses, reach a replica without the window's image
  while another replica holds it. Each try is balanced on its own, so
  this needs a balancer that keeps sending one server to the same
  replica, and that replica staying in service that long. An old replica
  stays in service until the replica that replaces the one before it is
  ready, which is seconds for a normal start and at most the five minutes
  the startup probe allows. This bound holds for the next script and the
  config. A kernel or initrd gets longer: the loader runs a script that
  gave up again.
- **An endpoint with no replica ready** for longer than the same retries,
  whatever the cause.

In the first three its server gets 503 until the loader gives up, and the
operation fails when the 20 minute fetch window ends, with `the fetch
window ended with no installer running`. Nothing was written to the disk.
Create the installation or commission again.

### A replica without a window's boot files

A replica writes one `generation-not-held` event to its log each time it
answers a `GET` for a window's loader with its own loader in place of the
one the window names, and each time it refuses the script, the kernel, the
initrd or the config of a window whose installer or burn-in image it does
not hold. A `HEAD` for the loader writes none, and neither does a loader
request for another boot root or address:

```json
{"event":"generation-not-held","window":"<key>","device":"<namespace>/<name>","source":"203.0.113.20","kind":"loader","named":"sha256:<hex>","outcome":"own-loader-served","served":"sha256:<hex>"}
{"event":"generation-not-held","window":"<key>","device":"<namespace>/<name>","source":"203.0.113.20","kind":"installer","named":"sha256:<hex>","outcome":"refused"}
```

- `kind` is `loader`, `installer` or `burn-in-image`, and `named` is the
  digest the window names.
- `outcome` is `own-loader-served` when the replica answered the window's
  loader address with its own loader, and `served` is then that loader's
  digest. It is `refused` when the replica answered 503 for the script,
  the kernel, the initrd or the config.

`own-loader-served` reports no failure. Every loader of one boot root and
address can run any window, so the server boots from the loader it was
given.

A few `refused` events during a rollout are expected: the server asks
again and reaches a replica that holds the files. Compare `named` with the
`installersHeld` and `burnInsHeld` of each replica's `serving` event. When
no replica lists the digest, the window's server cannot boot, and the
operation ends as the first three cases of
[what can still fail an install](#what-can-still-fail-an-install)
describe. The event is only in the log. The endpoint exposes no metrics
and writes no Kubernetes Events.

### The boot files of earlier builds

The image keeps its own build's files where they always were: `ipxe.efi`,
`root.pem`, `installer/` and `burnin/` under `/boot`. The files of earlier
builds are under `/boot/previous`, each filed under the digest a window
names it by:

```text
/boot/GENERATIONS
/boot/previous/loader/<hex>/ipxe.efi
/boot/previous/installer/<hex>/{SHA256SUMS,vmlinuz,installer.cpio.gz}
/boot/previous/burnin/<hex>/{SHA256SUMS,vmlinuz,burnin.cpio.gz}
```

`GENERATIONS` is the index. Its first line names the boot root and the
boot address the generations were built for. Each further line is one
generation, the image's own first and then the earlier ones newest first:

```text
scope <sha256 of root.pem> <boot address>
sha256:<loader> sha256:<installer> sha256:<burn-in image>
sha256:<loader> sha256:<installer> sha256:<burn-in image>
```

A build carries earlier generations only from an image whose build record
it verified; see
[the build record of a previous image](https-boot-diagnostic.md#the-build-record-of-a-previous-image).

A file that did not change between two builds is in the image once. Most
builds change no boot file and add no generation: only a build whose
loader, installer or burn-in image differs from the one before does.

The endpoint reads `/boot/previous` when it starts. It checks every loader
against the digest it is filed under and every image against its
`SHA256SUMS` and the digest of that file, and refuses to start when one
does not match. It then logs what it holds with the `serving` event:

```json
{"event":"serving","loadersHeld":"sha256:<hex>","installersHeld":"sha256:<hex>,sha256:<hex>","burnInsHeld":"sha256:<hex>,sha256:<hex>"}
```

Each list starts with the build's own digest. The files are served from
disk, so earlier generations add to the image and not to the endpoint's
memory, apart from about a megabyte for each earlier loader. Checking
three generations at start took under half a second where it was measured.

Each generation that changes both images adds about 195 MB to the image:
about 109 MB for an installer and 86 MB for a burn-in image. An image with
three full generations is about 590 MB against about 205 MB for one. The
number is the build argument `BOOT_GENERATIONS`; see
[the image](https-boot-diagnostic.md#image).

The constant loader address and the
[boot diagnostic](https-boot-diagnostic.md) always get the build's own
loader. Only a window's own loader address serves an earlier one.

### Windows left behind

Nothing has to be cleaned up by hand:

- A window that has ended, closed or expired, stays as an object so the
  worker can still read how it ended. It holds no slot. Its Secret is
  emptied of every plaintext value at the next window request any replica
  handles.
- The endpoint keeps the 64 most recent ended windows and deletes
  older ones when a new window is opened.
- An open that died between writing its window and writing the window's
  Secret leaves a window nothing can serve. Every replica deletes such a
  window once it is 30 seconds old.
- A window's Secret is owned by its window, so the cluster's garbage
  collector removes it with the window.

Deleting the objects in the window namespace by hand is safe when no
operation is in flight.

### The boot diagnostic needs one replica

The [HTTPS boot diagnostic](https-boot-diagnostic.md#boot-service) reads
delivery records that each replica keeps in its own memory. They are not in
the API. A diagnostic passes only when one replica answered the worker's
first read, served the loader, served the marker and answered the worker's
later reads. With two replicas:

- it never passes when it should not. A pass needs the loader and the
  marker in the records of the replica the worker first read;
- it passes about one time in four when connections are spread evenly,
  because the server's two fetches must both reach the replica the worker
  reads;
- otherwise it ends with the delivery unknown, when one of the worker's
  reads reached the other replica, or failed with `no complete loader
  delivery and marker from the server within the bound` or `the loader was
  delivered but its marker never arrived within the bound`, when a fetch
  did. Neither says anything about the server.

To run a diagnostic that means something, scale the Deployment to one
replica for its length and back afterwards. Installs and burn-ins in flight
are not affected: their windows are in the API and the replica that is left
serves them.

## What the environment provides

The endpoint needs these from the cluster it runs in:

- The `BootWindow` CRD, the window namespace, the ServiceAccount, the Role
  and RoleBinding, and the admission policy, all in the bundle. Whoever
  applies them needs the right to create a CRD, a Namespace and an
  admission policy. A replica that starts without them never turns ready.
- Access to the cluster's API server in any NetworkPolicy that selects it.
- The bundle's Deployment strategy, replica count, termination grace period
  and mounted ServiceAccount token. An environment that changes
  `FLEET_BOOT_SHUTDOWN_DELAY` or `FLEET_BOOT_SHUTDOWN_TIMEOUT` sets the
  grace period to their sum plus at least 15 seconds.
- A Service that does not publish not-ready addresses, so a stopping
  replica leaves it.
- A load balancer in front of the boot port that keeps the client address,
  sends to ready replicas only, and spreads new connections over them, so
  the retry of a request can reach the other replica. If it takes longer
  than 75 seconds to stop sending to a Pod that turned unready, raise
  `FLEET_BOOT_SHUTDOWN_DELAY` to cover it.
- At least two nodes the endpoint can be scheduled on.
- Site workers on the same bundle. A worker that does not name a loader
  when it opens a window is refused, and every install and burn-in is
  refused before anything is sent to a server.

Every published bundle names a boot image its own publish run built. That
image trusts the boot root and calls the boot address of one publish line,
`main` or release tags, so apply a bundle only in the environment that line
was built for. The Deployment sets `FLEET_BOOT_PREVIOUS_DIR` to the image's
own directory, so the boot files of earlier builds need no setting.
