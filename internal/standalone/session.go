package standalone

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/staging"
	"go.datum.net/fleet/internal/tenancy"
)

// PhaseSession opens a customer's BMC management session on the first
// consumer's Machine, drives it with the real connector, and deletes the
// Machine while the session serves.
const PhaseSession = "session"

// standaloneAuthority is the authority the standalone identities carry. A
// namespace stands in for each project.
const standaloneAuthority = "standalone"

// Session is what the session phase needs beside the Runner.
type Session struct {
	// Config reaches the API as the Metal provider. The session controller's
	// watches use it.
	Config *rest.Config
	// Scheme decodes every kind the phase reads.
	Scheme *runtime.Scheme
	// Gateways reads a session's connection, as fleet-manager does: the
	// operation's progress and the site's relay endpoint.
	Gateways staging.SessionGateways
	// Connector is the datumctl-metal plugin binary. The smoke runs its bmc
	// command with a kubeconfig, which skips the Bare Metal access check.
	Connector string
	// CustomerToken is the customer's ServiceAccount token file. The
	// customer may open sessions in the first consumer namespace and
	// nothing else.
	CustomerToken string
	// RelayCA is the PEM file of roots that trust the relay.
	RelayCA string
	// Forbidden are values the customer's session must never show, such as
	// the BMC's address and key digest.
	Forbidden []string
}

// redfishSystem is the part of a ComputerSystem the phase reads.
type redfishSystem struct {
	ID            string `json:"Id"`
	PowerState    string `json:"PowerState"`
	LastResetTime string `json:"LastResetTime"`
	Boot          struct {
		Enabled string `json:"BootSourceOverrideEnabled"`
		Target  string `json:"BootSourceOverrideTarget"`
	} `json:"Boot"`
}

// sessionRecorder keeps every status the customer's session showed, so the
// phase reads the result even though the connector deletes the session as
// it exits.
type sessionRecorder struct {
	mu       sync.Mutex
	statuses []fleetv1.MachineManagementSessionStatus
	objects  [][]byte
}

func (s *sessionRecorder) record(object any) {
	session, ok := object.(*fleetv1.MachineManagementSession)
	if !ok {
		return
	}
	data, _ := json.Marshal(session)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses = append(s.statuses, session.Status)
	s.objects = append(s.objects, data)
}

func (s *sessionRecorder) ended() *fleetv1.MachineManagementSessionStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	for index := range s.statuses {
		if s.statuses[index].Phase == fleetv1.SessionEnded {
			status := s.statuses[index]
			return &status
		}
	}
	return nil
}

func (s *sessionRecorder) ready() *fleetv1.MachineManagementSessionStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	for index := range s.statuses {
		if s.statuses[index].Phase == fleetv1.SessionReady {
			status := s.statuses[index]
			return &status
		}
	}
	return nil
}

func (s *sessionRecorder) leaked(forbidden []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, object := range s.objects {
		for _, value := range forbidden {
			if value != "" && bytes.Contains(object, []byte(value)) {
				return fmt.Errorf("the customer's session shows %q", value)
			}
		}
	}
	return nil
}

func (r Runner) session(ctx context.Context) error {
	s := r.Session
	if s == nil || s.Config == nil || s.Scheme == nil || s.Gateways == nil || s.Connector == "" || s.CustomerToken == "" {
		return errors.New("standalone: the session phase needs its API, gateways, connector and customer token")
	}
	first, err := r.claim(ctx, r.Options.FirstNamespace)
	if err != nil {
		return err
	}
	held, err := r.Allocator.Get(ctx, first.machine)
	if err != nil {
		return err
	}
	if held == nil || held.Status.Phase != fleetv1.AllocationActive {
		return errors.New("the first Machine holds no active allocation")
	}
	handler, err := r.sessionHandler(ctx, first)
	if err != nil {
		return err
	}

	// The Metal provider's session controller, on watches: a customer's
	// session and the operation that serves it each wake it.
	controllerCtx, stopController := context.WithCancel(ctx)
	defer stopController()
	recorder := &sessionRecorder{}
	controllerDone, err := r.runSessionController(controllerCtx, handler, recorder)
	if err != nil {
		return err
	}
	defer func() {
		stopController()
		<-controllerDone
	}()

	// The customer's connector, as datumctl runs it.
	dir, err := os.MkdirTemp("", "fleet-session-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	kubeconfig, err := r.customerKubeconfig(dir)
	if err != nil {
		return err
	}
	connector := exec.CommandContext(ctx, s.Connector, "bmc", "--kubeconfig", kubeconfig, "--namespace", r.Options.FirstNamespace,
		"--profile", string(ops.ProfileBoot), "--ttl", "10m", "--relay-ca-file", s.RelayCA, r.Options.ClaimName)
	connector.Env = append(os.Environ(), "TMPDIR="+dir)
	connector.Stderr = os.Stderr
	stdout, err := connector.StdoutPipe()
	if err != nil {
		return err
	}
	if err := connector.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	credentials := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			fmt.Println("connector: " + line)
			if path, ok := strings.CutPrefix(line, "Credentials: "); ok {
				credentials <- path
			}
		}
		exited <- connector.Wait()
	}()
	defer func() {
		if connector.ProcessState == nil {
			_ = connector.Process.Signal(os.Interrupt)
		}
	}()
	var credentialsPath string
	select {
	case credentialsPath = <-credentials:
	case err := <-exited:
		return fmt.Errorf("the connector exited before the session was ready: %v", err)
	case <-time.After(r.Options.Wait):
		return errors.New("timed out waiting for the connector's local Redfish endpoint")
	case <-ctx.Done():
		return ctx.Err()
	}
	local, err := readLocal(credentialsPath)
	if err != nil {
		return err
	}
	// The connector saw Ready through its own watch; the controller's cache
	// may see it a moment later.
	if err := r.await(ctx, "the customer's session shows Ready", func() (bool, error) { return recorder.ready() != nil, nil }); err != nil {
		return err
	}
	ready := recorder.ready()
	if ready.Connection == nil || len(ready.Connection.RelayURLs) == 0 || ready.Connection.RouteID == "" || ready.Connection.GatewayPin == "" {
		return errors.New("the connector connected before the customer's session showed Ready with its connection")
	}

	// The System, a power cycle and a one-time network boot, through the
	// session. Each read comes from the simulated BMC.
	before, err := local.system(ctx)
	if err != nil {
		return err
	}
	if err := local.send(ctx, http.MethodPost, before.path+"/Actions/ComputerSystem.Reset", `{"ResetType":"PowerCycle"}`, http.StatusNoContent); err != nil {
		return fmt.Errorf("power cycle: %w", err)
	}
	cycled, err := local.system(ctx)
	if err != nil {
		return err
	}
	if cycled.PowerState != "On" || cycled.LastResetTime == "" || cycled.LastResetTime == before.LastResetTime {
		return fmt.Errorf("the BMC did not show the power cycle: power %s, last reset %q before %q", cycled.PowerState, cycled.LastResetTime, before.LastResetTime)
	}
	if err := local.send(ctx, http.MethodPatch, before.path, `{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Pxe"}}`, http.StatusNoContent); err != nil {
		return fmt.Errorf("one-time network boot: %w", err)
	}
	booted, err := local.system(ctx)
	if err != nil {
		return err
	}
	if booted.Boot.Enabled != "Once" || booted.Boot.Target != "Pxe" {
		return fmt.Errorf("the BMC did not show the one-time network boot: %s %s", booted.Boot.Enabled, booted.Boot.Target)
	}
	// The session's Redfish profile has no accounts.
	if err := local.send(ctx, http.MethodGet, "/redfish/v1/AccountService", "", http.StatusNotFound); err != nil {
		return fmt.Errorf("the account service: %w", err)
	}
	fmt.Println("session: the BMC showed the power cycle and the one-time network boot; the account service was refused")

	operation, err := r.sessionOperation(ctx, handler)
	if err != nil {
		return err
	}
	if operation.Status.Phase.Ended() {
		return fmt.Errorf("the session's operation ended before the Machine was deleted: %s %s", operation.Status.Phase, operation.Status.Reason)
	}

	// The customer deletes the Machine. Its release stops the session, and
	// the release's wipe waits for the session's result.
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(first.claim), first.claim); err != nil {
		return err
	}
	uid, version := first.claim.UID, first.claim.ResourceVersion
	if err := r.Client.Delete(ctx, first.claim, client.Preconditions{UID: &uid, ResourceVersion: &version}); err != nil {
		return fmt.Errorf("delete the first Machine: %w", err)
	}
	var wipe *ops.DeviceWipe
	if err := r.await(ctx, "the release creates its wipe", func() (bool, error) {
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(held), held); err != nil {
			return false, err
		}
		if _, err := r.Allocator.Release(ctx, held, first.machine); err != nil && !errors.Is(err, allocation.ErrCleaningBlocked) {
			return false, err
		}
		found, err := r.releaseWipe(ctx, held.Name)
		wipe = found
		return found != nil, err
	}); err != nil {
		return err
	}
	if err := r.await(ctx, "the session's operation ends", func() (bool, error) {
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
			return false, err
		}
		return operation.Status.Phase.Ended(), nil
	}); err != nil {
		return err
	}
	if operation.Status.Phase != ops.PhaseSucceeded || operation.Status.Reason != custody.ReasonStopped {
		return fmt.Errorf("the session's operation ended %s %s, want Succeeded Stopped", operation.Status.Phase, operation.Status.Reason)
	}
	if err := provenCommands(operation, ops.SessionPowerCycle, ops.SessionBootOnceNetwork); err != nil {
		return err
	}

	// The stream is closed: the next command never reaches the BMC.
	if err := local.send(ctx, http.MethodPost, before.path+"/Actions/ComputerSystem.Reset", `{"ResetType":"ForceOff"}`, http.StatusNoContent); err == nil {
		return errors.New("a command after the session stopped was accepted")
	}
	select {
	case <-exited:
	case <-time.After(r.Options.Wait):
		return errors.New("the connector kept running after its session stopped")
	}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
		return err
	}
	if err := provenCommands(operation, ops.SessionPowerCycle, ops.SessionBootOnceNetwork); err != nil {
		return fmt.Errorf("after the stop: %w", err)
	}

	// The customer's session recorded the result before it went.
	if err := r.await(ctx, "the customer's session records its result", func() (bool, error) { return recorder.ended() != nil, nil }); err != nil {
		return err
	}
	ended := recorder.ended()
	if result := ended.Result; result == nil || result.Outcome != fleetv1.SessionSucceeded || result.Reason != custody.ReasonStopped || len(result.Steps) != 2 ||
		result.Steps[0].Action != ops.SessionPowerCycle || result.Steps[1].Action != ops.SessionBootOnceNetwork || !result.Steps[0].Proven || !result.Steps[1].Proven {
		return fmt.Errorf("the customer's session ended with %+v", ended.Result)
	}
	if err := recorder.leaked(append(slices.Clone(s.Forbidden), operation.Name, operation.Spec.DeviceRef.Name, r.Options.ProviderNamespace, local.password)); err != nil {
		return err
	}
	if err := r.await(ctx, "the customer's session is deleted", func() (bool, error) {
		var sessions fleetv1.MachineManagementSessionList
		if err := r.Client.List(ctx, &sessions, client.InNamespace(r.Options.FirstNamespace)); err != nil {
			return false, err
		}
		return len(sessions.Items) == 0, nil
	}); err != nil {
		return err
	}

	// The wipe was admitted only after the session's result.
	if err := r.await(ctx, "the release's wipe is admitted", func() (bool, error) {
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(wipe), wipe); err != nil {
			return false, err
		}
		return wipe.Status.AdmittedAt != nil, nil
	}); err != nil {
		return err
	}
	finished := operation.Status.FinishedAt
	if finished == nil || wipe.Status.AdmittedAt.Before(finished) || wipe.Status.Fence <= operation.Status.Fence {
		return fmt.Errorf("the wipe was admitted at %v, fence %d, before the session ended at %v, fence %d", wipe.Status.AdmittedAt, wipe.Status.Fence, finished, operation.Status.Fence)
	}
	fmt.Printf("session: stopped by the release with 2 proven commands; the wipe was admitted after it at fence %d\n", wipe.Status.Fence)
	return nil
}

// sessionHandler is fleet-manager's session controller for the first
// consumer namespace, which stands in for a project.
func (r Runner) sessionHandler(ctx context.Context, first claim) (staging.SessionHandler, error) {
	consumer := r.consumerOf(first)
	provider, err := tenancy.Namespaces{Client: r.Client}.Resolve(ctx, tenancy.Namespace(r.Options.ProviderNamespace))
	if err != nil {
		return staging.SessionHandler{}, err
	}
	return staging.SessionHandler{
		Handler: staging.Handler{
			Public: r.Client, Live: r.Client, Provider: r.Client, ProviderLive: r.Client, Allocator: r.Allocator, Now: r.Now,
			Project:         controller.ProjectIdentity{AuthorityID: standaloneAuthority, RouteName: r.Options.FirstNamespace, UID: consumer.UID},
			ProviderProject: controller.ProjectIdentity{AuthorityID: standaloneAuthority, RouteName: r.Options.ProviderNamespace, UID: provider.UID},
			ServeSessions:   true,
		},
		Gateways: r.Session.Gateways,
		Consumer: &consumer,
	}, nil
}

// runSessionController runs the session controller until ctx ends. It
// watches the customer's sessions and the provider's DeviceManagementSessions,
// and records every status the customer's session shows.
func (r Runner) runSessionController(ctx context.Context, sessions staging.SessionHandler, recorder *sessionRecorder) (<-chan struct{}, error) {
	mgr, err := ctrl.NewManager(r.Session.Config, ctrl.Options{
		Scheme:                 r.Session.Scheme,
		Metrics:                server.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache: ctrlcache.Options{
			DefaultNamespaces: map[string]ctrlcache.Config{r.Options.FirstNamespace: {}, r.Options.ProviderNamespace: {}},
			ByObject: map[client.Object]ctrlcache.ByObject{
				&fleetv1.MachineManagementSession{}: {Namespaces: map[string]ctrlcache.Config{r.Options.FirstNamespace: {}}},
				&ops.DeviceManagementSession{}:      {Namespaces: map[string]ctrlcache.Config{r.Options.ProviderNamespace: {}}},
			},
		},
	})
	if err != nil {
		return nil, err
	}
	cache := mgr.GetCache()
	reconciler := reconcile.Func(func(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
		session := &fleetv1.MachineManagementSession{}
		if err := cache.Get(ctx, request.NamespacedName, session); apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		} else if err != nil {
			return reconcile.Result{}, err
		}
		outcome := sessions.ReconcileEvent(ctx, manager.ProjectRequest{AuthorityID: sessions.Project.AuthorityID, ProjectUID: sessions.Project.UID,
			Namespace: session.Namespace, Name: session.Name, UID: session.UID})
		return reconcile.Result{}, outcome.RetryError
	})
	// An operation's phase, connection and result wake the customer's
	// session it serves.
	toSession := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
		uid := object.GetLabels()[fleetv1.LabelSessionUID]
		var list fleetv1.MachineManagementSessionList
		if uid == "" || cache.List(ctx, &list, client.InNamespace(r.Options.FirstNamespace)) != nil {
			return nil
		}
		var requests []reconcile.Request
		for index := range list.Items {
			if string(list.Items[index].UID) == uid {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[index])})
			}
		}
		return requests
	})
	if err := builder.ControllerManagedBy(mgr).Named("standalone-sessions").
		For(&fleetv1.MachineManagementSession{}).
		Watches(&ops.DeviceManagementSession{}, toSession).
		Complete(reconciler); err != nil {
		return nil, err
	}
	informer, err := cache.GetInformer(ctx, &fleetv1.MachineManagementSession{})
	if err != nil {
		return nil, err
	}
	if _, err := informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(object any) { recorder.record(object) },
		UpdateFunc: func(_, object any) { recorder.record(object) },
	}); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := mgr.Start(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "session controller:", err)
		}
	}()
	return done, nil
}

// sessionOperation is the DeviceManagementSession that serves the first
// consumer's one session.
func (r Runner) sessionOperation(ctx context.Context, sessions staging.SessionHandler) (*ops.DeviceManagementSession, error) {
	var list ops.DeviceManagementSessionList
	if err := r.Client.List(ctx, &list, client.InNamespace(r.Options.ProviderNamespace), client.MatchingLabels{fleetv1.LabelConsumerUID: string(sessions.Project.UID)}); err != nil {
		return nil, err
	}
	var open []ops.DeviceManagementSession
	for _, operation := range list.Items {
		if !operation.Status.Phase.Ended() {
			open = append(open, operation)
		}
	}
	if len(open) != 1 {
		return nil, fmt.Errorf("want one open DeviceManagementSession for the first consumer, found %d", len(open))
	}
	return &open[0], nil
}

// releaseWipe is the wipe the allocation's release created.
func (r Runner) releaseWipe(ctx context.Context, allocationName string) (*ops.DeviceWipe, error) {
	var list ops.DeviceWipeList
	if err := r.Client.List(ctx, &list, client.InNamespace(r.Options.ProviderNamespace)); err != nil {
		return nil, err
	}
	for index := range list.Items {
		if reference := list.Items[index].Spec.Authority.AllocationRef; reference != nil && reference.Name == allocationName {
			return &list.Items[index], nil
		}
	}
	return nil, nil
}

// provenCommands checks the operation's evidence lists exactly these
// commands, in order, each proven.
func provenCommands(operation *ops.DeviceManagementSession, want ...ops.SessionCommand) error {
	if operation.Status.Evidence == nil {
		return errors.New("the session's operation has no evidence")
	}
	var evidence ops.SessionEvidence
	if err := json.Unmarshal(operation.Status.Evidence.Raw, &evidence); err != nil {
		return err
	}
	if evidence.Connection != nil || len(evidence.Commands) != len(want) {
		return fmt.Errorf("the session's evidence is %s", operation.Status.Evidence.Raw)
	}
	for index, command := range evidence.Commands {
		if command.Command != want[index] || !command.Proven {
			return fmt.Errorf("the session's evidence is %s", operation.Status.Evidence.Raw)
		}
	}
	return nil
}

// customerKubeconfig writes a kubeconfig for the customer's identity, as
// datumctl would select a project.
func (r Runner) customerKubeconfig(dir string) (string, error) {
	config := r.Session.Config
	ca := config.TLSClientConfig.CAFile
	if ca == "" {
		return "", errors.New("the API connection names no CA file")
	}
	data, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Config", "current-context": "customer",
		"clusters": []any{map[string]any{"name": "standalone", "cluster": map[string]any{"server": config.Host, "certificate-authority": ca}}},
		"users":    []any{map[string]any{"name": "customer", "user": map[string]any{"tokenFile": r.Session.CustomerToken}}},
		"contexts": []any{map[string]any{"name": "customer", "context": map[string]any{"cluster": "standalone", "user": "customer", "namespace": r.Options.FirstNamespace}}},
	})
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "kubeconfig")
	return path, os.WriteFile(path, data, 0o600)
}

// localRedfish is the connector's loopback Redfish endpoint.
type localRedfish struct {
	endpoint, username, password string
	http                         *http.Client
}

func readLocal(path string) (*localRedfish, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var announced struct {
		Endpoint string `json:"endpoint"`
		Username string `json:"username"`
		Password string `json:"password"`
		CABundle string `json:"caBundle"`
	}
	if err := json.Unmarshal(data, &announced); err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(announced.CABundle)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("the connector's CA bundle holds no certificate")
	}
	return &localRedfish{endpoint: strings.TrimSuffix(strings.TrimSuffix(announced.Endpoint, "/"), "/redfish/v1"), username: announced.Username, password: announced.Password,
		http: &http.Client{Timeout: 3 * time.Minute, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}}, nil
}

func (l *localRedfish) do(ctx context.Context, method, path, body string) (int, []byte, error) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, l.endpoint+path, reader)
	if err != nil {
		return 0, nil, err
	}
	request.SetBasicAuth(l.username, l.password)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := l.http.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return response.StatusCode, data, err
}

func (l *localRedfish) send(ctx context.Context, method, path, body string, want int) error {
	status, data, err := l.do(ctx, method, path, body)
	if err != nil {
		return err
	}
	if status != want {
		return fmt.Errorf("%s %s: status %d, want %d: %s", method, path, status, want, data)
	}
	return nil
}

type systemRead struct {
	redfishSystem
	path string
}

// system reads the session's one System.
func (l *localRedfish) system(ctx context.Context) (systemRead, error) {
	status, data, err := l.do(ctx, http.MethodGet, "/redfish/v1/Systems", "")
	if err != nil || status != http.StatusOK {
		return systemRead{}, fmt.Errorf("read the systems: status %d: %v", status, err)
	}
	var collection struct {
		Members []struct {
			ID string `json:"@odata.id"`
		} `json:"Members"`
	}
	if err := json.Unmarshal(data, &collection); err != nil || len(collection.Members) != 1 {
		return systemRead{}, fmt.Errorf("the session serves %d systems: %v", len(collection.Members), err)
	}
	path := collection.Members[0].ID
	status, data, err = l.do(ctx, http.MethodGet, path, "")
	if err != nil || status != http.StatusOK {
		return systemRead{}, fmt.Errorf("read the system: status %d: %v", status, err)
	}
	read := systemRead{path: path}
	return read, json.Unmarshal(data, &read.redfishSystem)
}
