package staging

import (
	"context"
	"encoding/json"
	"net/netip"
	"slices"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/manager"
)

const (
	firstBootVerified = "The installed OS reported its first boot from the target disk."
	// addressUnknown follows firstBootVerified for an OS that has SSH keys.
	addressUnknown = " Fleet cannot confirm a public address for this server, so ask the provider for it."
)

// notPublic lists the blocks of the IANA special-purpose address registries
// that no server on the internet has, and multicast. Of IPv6, only
// globalUnicast is assigned to such servers at all.
var (
	globalUnicast = netip.MustParsePrefix("2000::/3")
	notPublic     = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // this network
		netip.MustParsePrefix("10.0.0.0/8"),      // private
		netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT
		netip.MustParsePrefix("127.0.0.0/8"),     // loopback
		netip.MustParsePrefix("169.254.0.0/16"),  // link-local
		netip.MustParsePrefix("172.16.0.0/12"),   // private
		netip.MustParsePrefix("192.0.0.0/24"),    // protocol assignments
		netip.MustParsePrefix("192.0.2.0/24"),    // documentation
		netip.MustParsePrefix("192.88.99.0/24"),  // 6to4 relays, deprecated
		netip.MustParsePrefix("192.168.0.0/16"),  // private
		netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
		netip.MustParsePrefix("198.51.100.0/24"), // documentation
		netip.MustParsePrefix("203.0.113.0/24"),  // documentation
		netip.MustParsePrefix("224.0.0.0/4"),     // multicast
		netip.MustParsePrefix("240.0.0.0/4"),     // reserved, and broadcast
		netip.MustParsePrefix("2001::/23"),       // protocol assignments, such as Teredo
		netip.MustParsePrefix("2001:db8::/32"),   // documentation
		netip.MustParsePrefix("2002::/16"),       // 6to4
		netip.MustParsePrefix("3fff::/20"),       // documentation
	}
)

// publicAddress reports whether the address can be a server's own on the
// internet. It cannot tell a server's address from one a site's NAT shares.
func publicAddress(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsValid() || address.Zone() != "" || (address.Is6() && !globalUnicast.Contains(address)) {
		return false
	}
	return !slices.ContainsFunc(notPublic, func(prefix netip.Prefix) bool { return prefix.Contains(address) })
}

// reportedLogin is how to log in to an OS that was installed with SSH keys, or
// nil. The user is the one recorded when the operation was created. The address
// is the source of the first-boot report that custody verified, and empty when
// that is not public. See InstallationHandler.login for whether a customer may see it.
func reportedLogin(operation *ops.DeviceInstallation) *fleetv1.InstallationLogin {
	user := operation.Annotations[ops.AnnotationLoginUser]
	if operation.Spec.PublicUserData == "" || !catalog.ValidLoginUser(user) {
		return nil
	}
	login := &fleetv1.InstallationLogin{User: user}
	var evidence ops.InstallationEvidence
	if raw := operation.Status.Evidence; raw == nil || json.Unmarshal(raw.Raw, &evidence) != nil || evidence.FirstBoot == nil {
		return login
	}
	if address, err := netip.ParseAddr(evidence.FirstBoot.From); err == nil && publicAddress(address) {
		login.Address = address.Unmap().String()
	}
	return login
}

// siteAskInterval is how often a finished Installation that shows an address
// asks whether its site is still tested. Every provider event wakes every
// Installation, and the answer is not in a cache.
const siteAskInterval = 5 * time.Minute

const (
	// siteAnswerWithin is how long after an operation finished its result
	// waits for the site to say whether SSH from the internet was tested. The
	// answer is missing when the read fails, when the site has not yet reported
	// on this server, or when Fleet cannot tell which site serves it. A site
	// reports within seconds, so ten minutes is for a failing read. It is what
	// customersKept gives one too. A longer outage costs only the address.
	siteAnswerWithin = 10 * time.Minute
	// siteAnswerGrace is the least time a manager waits from its own first
	// question. One that starts after siteAnswerWithin has not yet found out
	// which site serves the server, which takes one pass of its delivery loop.
	// A read of the site may take 30 seconds.
	siteAnswerGrace = time.Minute
)

// holding is the active allocation of the Installation's Machine, or nil once
// the Machine is being deleted or no longer holds its server, which another
// customer may get next.
func (h InstallationHandler) holding(ctx context.Context, consumer, provider client.Reader, installation *fleetv1.Installation) (*fleetv1.MachineAllocation, error) {
	var machine fleetv1.Machine
	if err := consumer.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: installation.Spec.MachineRef.Name}, &machine); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if installation.Status.MachineUID == "" || string(machine.UID) != installation.Status.MachineUID || machine.DeletionTimestamp != nil {
		return nil, nil
	}
	held := &fleetv1.MachineAllocation{}
	if err := provider.Get(ctx, client.ObjectKey{Namespace: h.Allocator.Namespace, Name: allocation.Name(h.machine(&machine))}, held); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if held.Status.Phase != fleetv1.AllocationActive {
		return nil, nil
	}
	if taken, err := h.recovering(ctx, provider, held); err != nil || taken {
		return nil, err
	}
	return held, nil
}

// login is the login to write with an operation's result. It has the reported
// address only if every site serving the server says that SSH from the
// internet was tested. A site that cannot be read, or has not reported, is an
// error until siteAnswerLeft runs out, which the returned time says: an address
// that is left out is never added later. After that the login has the user
// alone.
func (h InstallationHandler) login(ctx context.Context, installation *fleetv1.Installation, operation *ops.DeviceInstallation) (*fleetv1.InstallationLogin, time.Duration, error) {
	login := reportedLogin(operation)
	if login == nil {
		return nil, 0, nil
	}
	held, err := h.holding(ctx, h.consumerReader(), h.Allocator.Provider, installation)
	if err != nil || held == nil {
		return nil, 0, err
	}
	if login.Address == "" {
		return login, 0, nil
	}
	tested, known, err := h.Allocator.InternetSSHTested(ctx, held)
	if err == nil && !known {
		err = manager.InProgressError{Reason: "the site has not reported whether SSH from the internet was tested"}
	}
	if err != nil {
		if left := h.siteAnswerLeft(installation.UID, operation.Status.FinishedAt); left > 0 {
			return nil, left, err
		}
		log.FromContext(ctx).Info("the site did not say in time whether SSH from the internet was tested, so the login has no address", "namespace", installation.Namespace, "installation", installation.Name, "error", err.Error())
	}
	if !tested {
		login.Address = ""
	}
	return login, 0, nil
}

// siteAnswerLeft is how much longer a result waits for the site. The time runs
// from when the operation finished, which is stored, so that a manager restart
// does not start it again.
func (h InstallationHandler) siteAnswerLeft(installation types.UID, finished *metav1.Time) time.Duration {
	now := h.now()
	var until time.Time
	if finished != nil {
		until = finished.Add(siteAnswerWithin)
	}
	if h.siteWaits != nil {
		first, _ := h.siteWaits.LoadOrStore(installation, now)
		if grace := first.(time.Time).Add(siteAnswerGrace); grace.After(until) {
			until = grace
		}
	}
	return until.Sub(now)
}

// recheckLogin removes from a finished Installation what no longer stands of
// its login. It never adds: an address that was removed may be another
// server's by the time the site is tested again. The caches decide that the
// Machine still holds its server, and live reads decide that it does not.
func (h InstallationHandler) recheckLogin(ctx context.Context, installation *fleetv1.Installation) manager.Outcome {
	login := installation.Status.Login
	if login == nil {
		return manager.Outcome{}
	}
	held, err := h.holding(ctx, h.Public, h.Provider, installation)
	if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if held == nil {
		return h.dropLostLogin(ctx, installation)
	}
	if login.Address == "" || !h.siteAskDue(installation.UID) {
		return manager.Outcome{}
	}
	tested, known, err := h.Allocator.InternetSSHTested(ctx, held)
	if err == nil && known && !tested {
		// Not recorded as asked, so a write that fails is tried again at once.
		return h.setLogin(ctx, installation, &fleetv1.InstallationLogin{User: login.User})
	}
	h.siteAsked(installation.UID)
	if err != nil {
		// A site that cannot be read decides nothing, and must not hold back
		// the event's other work.
		log.FromContext(ctx).Info("cannot read whether SSH from the internet is still tested", "namespace", installation.Namespace, "installation", installation.Name, "error", err.Error())
	}
	return manager.Outcome{}
}

// dropLostLogin removes the login if live reads show that the Machine no
// longer holds its server.
func (h InstallationHandler) dropLostLogin(ctx context.Context, installation *fleetv1.Installation) manager.Outcome {
	if held, err := h.holding(ctx, h.consumerReader(), h.Allocator.Provider, installation); err != nil || held != nil {
		return manager.Outcome{RetryError: err}
	}
	return h.setLogin(ctx, installation, nil)
}

// removeLogin leaves the given part of a finished Installation's login, and the
// Ready message that goes with it.
func removeLogin(installation *fleetv1.Installation, left *fleetv1.InstallationLogin) {
	installation.Status.Login = left
	if ready := apiMeta.FindStatusCondition(installation.Status.Conditions, "Ready"); ready != nil {
		ready.Message = readyMessage(left)
	}
}

func (h InstallationHandler) setLogin(ctx context.Context, installation *fleetv1.Installation, login *fleetv1.InstallationLogin) manager.Outcome {
	updated := installation.DeepCopyObject().(*fleetv1.Installation)
	removeLogin(updated, login)
	if err := h.Public.Status().Update(ctx, updated); client.IgnoreNotFound(err) != nil {
		return manager.Outcome{RetryError: err}
	}
	h.forgetSiteAsk(installation.UID)
	return manager.Outcome{}
}

// siteAskDue reports whether the Installation's site was last asked long
// enough ago, or never by this manager.
func (h InstallationHandler) siteAskDue(installation types.UID) bool {
	if h.siteAsks == nil {
		return true
	}
	asked, ok := h.siteAsks.Load(installation)
	return !ok || h.now().Sub(asked.(time.Time)) >= siteAskInterval
}

func (h InstallationHandler) siteAsked(installation types.UID) {
	if h.siteAsks != nil {
		h.siteAsks.Store(installation, h.now())
	}
}

func (h InstallationHandler) forgetSiteAsk(installation types.UID) {
	for _, times := range []*sync.Map{h.siteAsks, h.siteWaits} {
		if times != nil {
			times.Delete(installation)
		}
	}
}

func (h InstallationHandler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// readyMessage is what a customer reads of an installation that succeeded.
func readyMessage(login *fleetv1.InstallationLogin) string {
	if login != nil && login.Address == "" {
		return firstBootVerified + addressUnknown
	}
	return firstBootVerified
}

// clearLogins removes the login from every Installation of the Machine, and
// what the Ready message says of it. It comes before the Machine's server is
// released, and when the provider takes the server back, because the next
// customer's server may have the same address. It reads past the cache, so
// that a login written a moment ago is not missed.
func (h Handler) clearLogins(ctx context.Context, namespace string, machine types.UID) error {
	var reader client.Reader = h.Public
	if h.Live != nil {
		reader = h.Live
	}
	var installations fleetv1.InstallationList
	if err := reader.List(ctx, &installations, client.InNamespace(namespace)); apiMeta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		// The project does not serve Installations.
		return nil
	} else if err != nil {
		return err
	}
	for index := range installations.Items {
		installation := &installations.Items[index]
		if installation.Status.Login == nil || installation.Status.MachineUID != string(machine) {
			continue
		}
		removeLogin(installation, nil)
		if err := h.Public.Status().Update(ctx, installation); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}
