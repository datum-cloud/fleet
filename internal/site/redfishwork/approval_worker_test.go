package redfishwork

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/testsupport/credentialauthority"
	"golang.org/x/crypto/ssh"
	auth "k8s.io/api/authorization/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func requireApprovalOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type approvalPeer struct {
	address    string
	secret     *core.Secret
	host       RunningHost
	executions atomic.Int64
	elapsed    atomic.Bool
}

func newApprovalPeer(t *testing.T) *approvalPeer {
	t.Helper()
	listen := func() net.Listener {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		requireApprovalOK(t, err)
		return listener
	}
	callback := listen()
	addr := callback.Addr().String()
	requireApprovalOK(t, callback.Close())
	listener := listen()
	t.Cleanup(func() { listener.Close() })
	cert := selfSigned(t)
	hostKey, err := ssh.NewSignerFromKey(cert.PrivateKey)
	requireApprovalOK(t, err)
	key := selfSigned(t).PrivateKey
	authKey, err := ssh.NewSignerFromKey(key)
	requireApprovalOK(t, err)
	privatePEM := func(key any) []byte {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		requireApprovalOK(t, err)
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	dir := t.TempDir()
	certificate, tlsKey := filepath.Join(dir, "cert"), filepath.Join(dir, "key")
	requireApprovalOK(t, os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0600))
	requireApprovalOK(t, os.WriteFile(tlsKey, privatePEM(cert.PrivateKey), 0600))
	peer := &approvalPeer{address: ssh.FingerprintSHA256(authKey.PublicKey()), secret: &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: site.SSHNamespace, Name: "key", UID: "ssh-secret"}, Type: core.SecretTypeSSHAuth, Data: map[string][]byte{core.SSHAuthPrivateKey: privatePEM(key)}}, host: RunningHost{Device: device, UID: "device", Endpoint: listener.Addr().String(), HostKey: ssh.FingerprintSHA256(hostKey.PublicKey()), Listen: addr, CallbackOrigin: "https://" + addr, CertFile: certificate, TLSKeyFile: tlsKey, CAFile: certificate}}
	config := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() != "root" || !bytes.Equal(key.Marshal(), authKey.PublicKey().Marshal()) {
			return nil, fmt.Errorf("unexpected synthetic SSH identity")
		}
		return nil, nil
	}}
	config.AddHostKey(hostKey)
	go func() {
		raw, err := listener.Accept()
		if err != nil {
			return
		}
		defer raw.Close()
		raw.SetDeadline(time.Now().Add(10 * time.Second))
		conn, channels, requests, err := ssh.NewServerConn(raw, config)
		if err != nil {
			return
		}
		defer conn.Close()
		go ssh.DiscardRequests(requests)
		incoming, ok := <-channels
		if !ok {
			return
		}
		ch, requests, err := incoming.Accept()
		if err != nil {
			return
		}
		defer ch.Close()
		for req := range requests {
			if req.Type != "exec" {
				req.Reply(false, nil)
				continue
			}
			var command struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &command); err != nil || command.Command != "exec /usr/bin/python3 -I -c '"+strings.ReplaceAll(runningWorkload, "'", "'\\''")+"'" {
				req.Reply(false, nil)
				return
			}
			peer.executions.Add(1)
			req.Reply(true, nil)
			var in struct {
				URL, Token, CA, UUID string
				Seconds              int
			}
			if json.NewDecoder(ch).Decode(&in) != nil || in.UUID != uuid || in.Seconds != 60 || !strings.HasPrefix(in.URL, peer.host.CallbackOrigin+"/commission/") {
				return
			}
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM([]byte(in.CA)) {
				return
			}
			httpClient := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
			defer httpClient.CloseIdleConnections()
			request, err := http.NewRequest(http.MethodPost, in.URL, strings.NewReader("passed"))
			if err != nil {
				return
			}
			request.Header.Set("Authorization", "Bearer "+in.Token)
			peer.elapsed.Store(true)
			response, err := httpClient.Do(request)
			if err != nil {
				return
			}
			response.Body.Close()
			if response.StatusCode != http.StatusNoContent {
				return
			}
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			return
		}
	}()
	return peer
}

type issuingReader struct {
	client.Reader
	authorize func(context.Context, client.ObjectKey) bool
	reads     int
}

type reviewAPI struct {
	dynamic.Interface
	reviews reviewEndpoint
}

func (api reviewAPI) Resource(resource schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	if resource == auth.SchemeGroupVersion.WithResource("selfsubjectaccessreviews") {
		return api.reviews
	}
	return api.Interface.Resource(resource)
}

type reviewEndpoint struct {
	dynamic.NamespaceableResourceInterface
	allows func(context.Context, *auth.ResourceAttributes) bool
}

func (endpoint reviewEndpoint) Create(ctx context.Context, obj *unstructured.Unstructured, _ metav1.CreateOptions, _ ...string) (*unstructured.Unstructured, error) {
	var review auth.SelfSubjectAccessReview
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &review); err != nil {
		return nil, err
	}
	result := obj.DeepCopy()
	result.Object["status"] = map[string]any{"allowed": endpoint.allows(ctx, review.Spec.ResourceAttributes)}
	return result, nil
}

func (reader *issuingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if !reader.authorize(ctx, key) {
		return fmt.Errorf("issuer denied %s", key)
	}
	reader.reads++
	return reader.Reader.Get(ctx, key, obj, opts...)
}

func TestApprovalWorkerBurnInAndRestart(t *testing.T) {
	for _, outcome := range []string{"verified-off", "unreadable-off", "after-settled-recovery"} {
		t.Run(outcome, func(t *testing.T) {
			testApprovalWorker(t, outcome == "unreadable-off", outcome == "after-settled-recovery")
		})
	}
}

func testApprovalWorker(t *testing.T, unknown, afterRecovery bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	lab := newLab(t)
	lab.power = "On"
	lab.graceful = true
	lab.offReadFailure = unknown
	peer := newApprovalPeer(t)
	now := time.Now().UTC().Truncate(time.Second)
	scheme := runtime.NewScheme()
	requireApprovalOK(t, inventory.AddToScheme(scheme))
	requireApprovalOK(t, ops.AddToScheme(scheme))
	requireApprovalOK(t, core.AddToScheme(scheme))
	memberAPI := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{coordination.Resource: coordination.Kind + "List"})
	provider := fake.NewClientBuilder().WithScheme(scheme).Build()
	issuer := coordination.Cell{ApprovalBMCNamespace: "bmc", Name: "west", Namespace: "coordination", API: memberAPI, ApprovalProviders: map[string]client.Reader{"provider": provider}}
	binding := ops.RunningHostBinding{Cell: issuer.Name, DeviceName: "server-example-001", DeviceUID: "device", JournalUID: "journal", JournalBindingID: strings.Repeat("a", 64), BMCEndpoint: lab.server.URL, BMCPin: lab.pin(), SystemID: "A", SystemUUID: uuid, BMCSecret: ops.PinnedSecretReference{Namespace: "bmc", Name: "admin", UID: "bmc-secret"}, Endpoint: peer.host.Endpoint, HostFingerprint: peer.host.HostKey, KeyFingerprint: peer.address, SSHSecret: ops.PinnedSecretReference{Namespace: peer.secret.Namespace, Name: peer.secret.Name, UID: string(peer.secret.UID)}}
	asset := inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: binding.DeviceName, Namespace: "default", UID: "device", Labels: map[string]string{"fleet.datumapis.com/burnin-target": "device"}}, Spec: inventory.DeviceSpec{BMC: &inventory.BMC{Endpoint: binding.BMCEndpoint}, Identity: inventory.DeviceIdentity{SystemUUID: uuid}}}
	content := planSpec(t, func(plan *ops.CommissioningPlanContent) {
		plan.BurnIn.Method = ops.RunningHostSSH
		plan.BurnIn.Image.Digest = workloadDigest()
	}).Plan.Content
	plan := ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "burn", Namespace: "default", UID: "plan", Generation: 1}, Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: "author"}, DeviceSelector: metav1.LabelSelector{MatchLabels: asset.Labels}, Content: content}}
	asset.Status.Discovery = &inventory.DeviceDiscovery{TLS: &inventory.ObservedTLS{Endpoint: binding.BMCEndpoint, PublicKeySHA256: binding.BMCPin}}
	operation, err := custody.NewCommissioning(&asset, &plan, ops.Creator{Username: "operator"}, "synthetic")
	requireApprovalOK(t, err)
	operation.Name = "commission"
	operation.UID = "operation"
	operation.Status.Phase = ops.PhaseAdmitted
	operation.Status.Admission = &ops.OperationAdmission{Fence: 2}
	digest, err := custody.SpecDigest(operation.Spec)
	requireApprovalOK(t, err)
	active := ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceCommissioning", Name: operation.Name}, Fence: 2, Phase: ops.PhaseAdmitted, InputDigest: digest, AdmittedAt: metav1.NewTime(now), Deadline: metav1.NewTime(now.Add(time.Hour)), Snapshot: ops.DeviceSnapshot{BMCEndpoint: binding.BMCEndpoint, BMCPublicKeySHA256: binding.BMCPin, SystemUUID: uuid, Extra: map[string]string{custody.PhysicalRouteKey: "route", custody.PhysicalCustodyUIDKey: "custody", custody.PhysicalOperationUIDKey: "operation", custody.PhysicalDeviceUIDKey: "device", custody.RunningHostAuthorityUIDKey: "synthetic-authority", custody.RunningHostJournalUIDKey: "journal", custody.RunningHostJournalBindingKey: binding.JournalBindingID, custody.RunningHostCellKey: issuer.Name, custody.SnapshotSystemID: binding.SystemID, custody.SnapshotSerialNumber: lab.serial}}}
	encoded, err := json.Marshal(binding)
	requireApprovalOK(t, err)
	active.Snapshot.Extra[custody.RunningHostBindingKey] = string(encoded)
	state := ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: asset.Name, Namespace: asset.Namespace, UID: "custody", Labels: map[string]string{ops.LabelDeviceUID: "device"}}, Spec: ops.DeviceCustodySpec{State: ops.CustodyVerified, Holder: ops.Holder{Type: ops.HolderService}, Fence: 2, ActiveOperation: &active}}
	line := custody.CutoverSuccessor{SimulatorCutover: custody.SimulatorCutover{JournalUID: binding.JournalUID, AuthorityUID: "synthetic-authority", CustodyUID: "custody", Revision: "1", Fence: 1, Transfer: strings.Repeat("b", 64)}, SettledRevision: "2", ReceiptUID: "receipt", GrantUID: "execution", RecoveryDigest: strings.Repeat("c", 64), InputDigest: digest}
	if afterRecovery {
		active.Fence, state.Spec.Fence, operation.Status.Admission.Fence = 3, 3, 3
		line.WritePins(active.Snapshot.Extra)
		evidence, err := json.Marshal(ops.RecoveryResultEvidence{Decision: ops.DecisionResolve, ConfirmedFence: 2, AssignmentDigest: line.RecoveryDigest, ReceiptUID: line.ReceiptUID})
		requireApprovalOK(t, err)
		state.Spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceRecovery", Name: "resolve"}, Fence: 2, Phase: ops.PhaseSucceeded, Evidence: &runtime.RawExtension{Raw: evidence}, FinishedAt: metav1.NewTime(now)}
	}
	for _, obj := range []client.Object{&asset, &plan, operation, &state} {
		requireApprovalOK(t, provider.Create(ctx, obj))
	}
	assignment, err := delivery.Assignment(&state, operation)
	requireApprovalOK(t, err)
	handoff := coordination.AssignmentName(assignment)
	hub := coordination.Hub{API: memberAPI, Namespace: issuer.Namespace, Cell: issuer.Name}
	requireApprovalOK(t, hub.Deliver(ctx, assignment, nil))
	handoffs := memberAPI.Resource(coordination.Resource).Namespace(issuer.Namespace)
	obj, err := handoffs.Get(ctx, handoff, metav1.GetOptions{})
	requireApprovalOK(t, err)
	obj.SetUID("handoff")
	_, err = handoffs.Update(ctx, obj, metav1.UpdateOptions{})
	requireApprovalOK(t, err)
	hash := coordination.Digest(binding.DeviceUID)
	journal := &unstructured.Unstructured{Object: map[string]any{"apiVersion": site.JournalResource.GroupVersion().String(), "kind": "DeviceCommissioningJournal", "spec": map[string]any{"deviceUID": binding.DeviceUID}, "status": map[string]any{"device": device, "memberBinding": map[string]any{"device": device, "deviceUID": binding.DeviceUID, "providerProject": "provider", "cell": issuer.Name, "enrollmentID": binding.JournalBindingID}, "fence": int64(0), "stopped": int64(0), "claim": "", "finished": false, "journal": []any{}, "completions": map[string]any{}}}}
	journal.SetName("device-" + hash[:32] + "." + hash[32:])
	journal.SetNamespace(issuer.Namespace)
	journal.SetUID("journal")
	journal.SetResourceVersion("1")
	journals := memberAPI.Resource(site.JournalResource).Namespace(issuer.Namespace)
	var review map[string]string
	if afterRecovery {
		delete(journal.Object, "status")
		requireApprovalOK(t, unstructured.SetNestedMap(journal.Object, map[string]any{"custodyUID": line.CustodyUID, "custodyResourceVersion": line.Revision, "coordinatorFence": line.Fence, "transferSHA256": line.Transfer}, "spec", "simulatorCutover"))
		review = map[string]string{"cutoverDecision": "simulator-only-exclusive-and-drained-v1", "cutoverTransferSHA256": line.Transfer, "simulatorOnlyEvidence": "example", "terminalPhysicalEffectsEvidence": "example", "exclusiveExecutionEvidence": "example"}
		publish := func(name, uid string, data map[string]string) {
			object := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true}}
			object.SetName(name)
			object.SetUID(types.UID(uid))
			object.SetCreationTimestamp(metav1.NewTime(now))
			requireApprovalOK(t, unstructured.SetNestedStringMap(object.Object, data, "data"))
			_, err := memberAPI.Resource(core.SchemeGroupVersion.WithResource("configmaps")).Namespace(issuer.Namespace).Create(ctx, object, metav1.CreateOptions{})
			requireApprovalOK(t, err)
		}
		publish(coordination.CutoverReceiptName, line.ReceiptUID, map[string]string{"decision": "confirm-resolve-to-none-v1", "authorityUID": line.AuthorityUID, "journalUID": line.JournalUID, "custodyUID": line.CustodyUID, "transferSHA256": line.Transfer, "fence": "2", "assignmentDigest": line.RecoveryDigest, "confirmationEvidence": "example"})
		publish(coordination.CutoverGrantName, line.GrantUID, map[string]string{"decision": "run-next-commissioning-v1", "authorityUID": line.AuthorityUID, "journalUID": line.JournalUID, "receiptUID": line.ReceiptUID, "settledRevision": line.SettledRevision, "recoveryDigest": line.RecoveryDigest, "inputDigest": line.InputDigest, "fence": "3", "expiresAt": now.Add(5 * time.Minute).Format(time.RFC3339)})
	}
	_, err = journals.Create(ctx, journal, metav1.CreateOptions{})
	requireApprovalOK(t, err)
	issuer.CredentialMetadata = credentialauthority.PublishWithEvidence(t, memberAPI, issuer.Namespace, issuer.Name, "provider", device, &binding, review)
	launch, err := issuer.CurrentLaunch(ctx, "", "provider", handoff)
	requireApprovalOK(t, err)
	pod := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod", "spec": map[string]any{"serviceAccountName": launch.Account, "containers": []any{map[string]any{"args": []any{"site-worker", "--cell", issuer.Name, "--handoff", handoff, "--launch-account", launch.Account}, "env": []any{map[string]any{"name": "FLEET_BURNIN_METHOD", "value": ops.RunningHostSSH}}}}}, "status": map[string]any{"phase": "Running"}}}
	pod.SetName("worker")
	pod.SetNamespace("workers")
	pod.SetUID("pod")
	pod.SetResourceVersion("1")
	_, err = memberAPI.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace("workers").Create(ctx, pod, metav1.CreateOptions{})
	requireApprovalOK(t, err)
	allows := func(ctx context.Context, attrs *auth.ResourceAttributes) bool {
		return issuer.AllowsCredential(ctx, "", "provider", "workers", auth.SubjectAccessReviewSpec{User: "system:serviceaccount:workers:" + launch.Account, Extra: map[string]auth.ExtraValue{"authentication.kubernetes.io/pod-name": {"worker"}, "authentication.kubernetes.io/pod-uid": {"pod"}}, ResourceAttributes: attrs})
	}
	reader := &issuingReader{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(peer.secret).Build(), authorize: func(ctx context.Context, key client.ObjectKey) bool {
		return allows(ctx, &auth.ResourceAttributes{Verb: "get", Resource: "secrets", Namespace: key.Namespace, Name: key.Name})
	}}
	sshKey := client.ObjectKeyFromObject(peer.secret)
	if reader.authorize(ctx, sshKey) {
		t.Fatal("SSH GET authorized before worker intent")
	}
	newRoot := func() string {
		root := t.TempDir()
		requireApprovalOK(t, os.Chmod(root, 0700))
		return root
	}
	outbox := newRoot()
	run := func(root string) (*site.Store, error) {
		worker := coordination.Cell{Name: issuer.Name, Namespace: issuer.Namespace, API: reviewAPI{memberAPI, reviewEndpoint{allows: allows}}, KubernetesJournal: true, LaunchAccount: launch.Account}
		store, err := worker.SelectMember(ctx, handoff, "", root, "provider", false)
		if err != nil {
			return nil, err
		}
		err = worker.WorkWithRunner(ctx, handoff, store, func() (*site.Runner, error) {
			r := commissioningRunner(t, lab)
			r.Site = worker.Name
			r.Store = store
			r.Results = site.NewResults(store)
			access := r.Access.(site.RedfishAccess)
			access.CommissioningDevice = device
			r.Access = access
			kind := r.Kinds["DeviceCommissioning"].(Commissioning)
			kind.Now = func() time.Time {
				if peer.elapsed.Load() {
					return time.Now().Add(time.Minute)
				}
				return time.Now()
			}
			kind.PowerOffBound = time.Second
			host := peer.host
			host.Signer = func(ctx context.Context) (ssh.Signer, error) {
				return worker.Enrollment.SSHSigner(ctx, reader, func(ctx context.Context) error { return worker.CheckWorkerSSH(ctx, *worker.Enrollment) })
			}
			kind.RunningHost = &host
			r.Kinds["DeviceCommissioning"] = kind
			return r, nil
		})
		return store, err
	}
	store, err := run(outbox)
	requireApprovalOK(t, err)
	result, found, err := site.NewResults(store).Get(device, assignment.Operation, assignment.Fence)
	requireApprovalOK(t, err)
	if !found {
		t.Fatalf("worker result: found=%v result=%+v", found, result)
	}
	if unknown {
		if result.Phase != ops.PhaseOutcomeUnknown || len(result.Evidence) != 0 {
			t.Fatalf("unverified shutdown: %+v", result)
		}
	} else {
		if result.Phase != ops.PhaseSucceeded {
			t.Fatal(result)
		}
		var evidence ops.CommissioningEvidence
		requireApprovalOK(t, json.Unmarshal(result.Evidence, &evidence))
		operation.Status.Snapshot = &assignment.Snapshot
		_, err = custody.DeviceCommissioningKind().Evidence(operation, result.Evidence)
		requireApprovalOK(t, err)
		if evidence.Result != ops.CommissioningPassed || evidence.BurnIn == nil || !evidence.BurnIn.RedfishOff {
			t.Fatalf("unverified commission: %+v", evidence)
		}
	}
	if reader.authorize(ctx, sshKey) {
		t.Fatal("SSH GET authorized after completion")
	}
	if _, err := run(newRoot()); !errors.Is(err, coordination.ErrNotDelivered) {
		t.Fatalf("restart: %v", err)
	}
	observer := coordination.Cell{Name: issuer.Name, Namespace: issuer.Namespace, API: memberAPI, KubernetesJournal: true}
	observed, err := observer.SelectMember(ctx, handoff, "", newRoot(), "provider", true)
	requireApprovalOK(t, err)
	_, found, err = site.NewResults(observed).Get(device, assignment.Operation, assignment.Fence)
	requireApprovalOK(t, err)
	if found {
		t.Fatal("missing outbox yielded a result")
	}
	observed, err = observer.SelectMember(ctx, handoff, "", outbox, "provider", true)
	requireApprovalOK(t, err)
	live, err := handoffs.Get(ctx, handoff, metav1.GetOptions{})
	requireApprovalOK(t, err)
	requireApprovalOK(t, observer.Publish(ctx, live, observed, site.NewResults(observed)))
	live, err = handoffs.Get(ctx, handoff, metav1.GetOptions{})
	requireApprovalOK(t, err)
	observation, ok, err := unstructured.NestedMap(live.Object, "status", "observation")
	requireApprovalOK(t, err)
	if !ok {
		t.Fatal("observer did not publish")
	}
	live.Object["status"] = map[string]any{"reflected": []any{map[string]any{"clusterName": issuer.Name, "observation": observation}}}
	hub.API = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{coordination.Resource: coordination.Kind + "List"}, live)
	delivered, err := hub.Results(ctx)
	requireApprovalOK(t, err)
	if len(delivered) != 1 || delivered[0].Device != device {
		t.Fatalf("expected one reflected result for %s; got %d", device, len(delivered))
	}
	jsonValue := func(value any) any {
		encoded, err := json.Marshal(value)
		requireApprovalOK(t, err)
		var decoded any
		requireApprovalOK(t, json.Unmarshal(encoded, &decoded))
		return decoded
	}
	if !reflect.DeepEqual(jsonValue(delivered[0].Result), jsonValue(result)) {
		t.Fatal("reflected result differs from worker result")
	}
	if peer.executions.Load() != 1 || reader.reads != 1 || lab.gracefulPosts != 1 || lab.effectCount() != 1 {
		t.Fatalf("SSH execs=%d Secret reads=%d shutdowns=%d total mutations=%d", peer.executions.Load(), reader.reads, lab.gracefulPosts, lab.effectCount())
	}
}
