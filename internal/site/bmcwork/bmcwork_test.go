package bmcwork

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/ipmi"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

const (
	device    = "default/server-example-001"
	uuid      = "00000000-0000-4000-8000-0000000000a1"
	otherUUID = "00000000-0000-4000-8000-0000000000b2"
	system    = "/redfish/v1/Systems/A"
	manager   = "/redfish/v1/Managers/M"
	tasks     = "/redfish/v1/TaskService"
)

type bmc struct {
	mu         sync.Mutex
	hung       bool
	recovers   bool
	down       int
	outage     int
	uuid       string
	after      string
	types      []string
	serves     string
	inserted   bool
	status     int
	dropAnswer bool
	stuck      bool
	rekeyAfter string
	rekeyed    bool
	requests   int
	fails      map[string]int
	tasks      []string
	updating   bool
	noAction   bool
	resets     []string
	server     *httptest.Server
}

func newBMC(t *testing.T) *bmc {
	t.Helper()
	certificate, replacement := selfSigned(t), selfSigned(t)
	b := &bmc{recovers: true, outage: 4, uuid: uuid, types: []string{"ForceRestart"}, serves: system, status: http.StatusNoContent}
	b.server = httptest.NewUnstartedServer(b)
	b.server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.rekeyed {
			return &tls.Config{Certificates: []tls.Certificate{replacement}}, nil
		}
		return nil, nil
	}}
	b.server.StartTLS()
	t.Cleanup(b.server.Close)
	return b
}

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func (b *bmc) pin() string {
	certificate, _ := x509.ParseCertificate(b.server.TLS.Certificates[0].Certificate[0])
	sum := sha256.Sum256(certificate.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func (b *bmc) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.resets)
}

func (b *bmc) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests++
	path := strings.TrimSuffix(r.URL.Path, "/")
	if r.Method != http.MethodGet {
		if path != manager+"/Actions/Manager.Reset" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct{ ResetType string }
		json.NewDecoder(r.Body).Decode(&body)
		b.resets = append(b.resets, body.ResetType)
		if b.status < 300 {
			b.down = b.outage
			b.hung = b.hung && !b.recovers
			if b.after != "" {
				b.uuid = b.after
			}
		}
		if b.dropAnswer {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(b.status)
		return
	}
	if path == b.rekeyAfter {
		b.rekeyed = true
	}
	if b.rekeyed {
		w.Header().Set("Connection", "close")
	}
	if b.down > 0 {
		b.down--
		panic(http.ErrAbortHandler)
	}
	if b.stuck {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if b.hung && path == system {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if status := b.fails[path]; status != 0 {
		w.WriteHeader(status)
		return
	}
	docs := map[string]any{
		"/redfish/v1":         map[string]any{"@odata.id": "/redfish/v1", "Systems": map[string]string{"@odata.id": "/redfish/v1/Systems"}, "Managers": map[string]string{"@odata.id": "/redfish/v1/Managers"}, "Tasks": map[string]string{"@odata.id": tasks}},
		tasks:                 map[string]any{"@odata.id": tasks},
		"/redfish/v1/Systems": map[string]any{"Members": []any{map[string]string{"@odata.id": system}}},
		system: map[string]any{"@odata.id": system, "Id": "A", "UUID": b.uuid, "PowerState": "On",
			"Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{"target": system + "/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": []string{"On", "ForceOff"}}}},
		"/redfish/v1/Managers": map[string]any{"Members": []any{map[string]string{"@odata.id": manager}}},
		manager: map[string]any{"@odata.id": manager, "Id": "M", "ManagerType": "BMC", "Links": map[string]any{"ManagerForServers": []any{map[string]string{"@odata.id": b.serves}}},
			"VirtualMedia": map[string]string{"@odata.id": manager + "/VirtualMedia"},
			"Actions":      map[string]any{"#Manager.Reset": map[string]any{"target": manager + "/Actions/Manager.Reset", "ResetType@Redfish.AllowableValues": b.types}}},
		manager + "/VirtualMedia":    map[string]any{"Members": []any{map[string]string{"@odata.id": manager + "/VirtualMedia/CD"}}},
		manager + "/VirtualMedia/CD": map[string]any{"Id": "CD", "Inserted": b.inserted},
	}
	if b.tasks != nil {
		docs[tasks] = map[string]any{"@odata.id": tasks, "Tasks": map[string]string{"@odata.id": tasks + "/Tasks"}}
		var members []any
		for index, state := range b.tasks {
			id := tasks + "/Tasks/" + strconv.Itoa(index)
			members = append(members, map[string]string{"@odata.id": id})
			docs[id] = map[string]any{"@odata.id": id, "TaskState": state}
		}
		docs[tasks+"/Tasks"] = map[string]any{"Members": members}
	}
	if b.noAction {
		delete(docs[manager].(map[string]any), "Actions")
	}
	if b.updating {
		docs["/redfish/v1"].(map[string]any)["UpdateService"] = map[string]string{"@odata.id": "/redfish/v1/UpdateService"}
		docs["/redfish/v1/UpdateService"] = map[string]any{"Status": map[string]string{"State": "Updating"}}
	}
	doc, ok := docs[path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	json.NewEncoder(w).Encode(doc)
}

type credentials struct{ pin string }

func (c credentials) Lookup(context.Context, string) (bmcdiscovery.Credential, bool, error) {
	return bmcdiscovery.Credential{Username: "operator", Password: "synthetic-secret", Pin: c.pin}, true, nil
}

func runner(b *bmc) *site.Runner {
	store := site.NewStore(nil)
	return &site.Runner{Site: "site-example-a", Store: store, Results: site.NewResults(store), Begun: &site.ProcessBeginnings{}, Poll: 10 * time.Millisecond,
		Access: site.RedfishAccess{Credentials: credentials{pin: b.pin()}, Snapshot: site.SnapshotKinds(Kind),
			Dial: func(endpoint, username, password, pin string) (*redfish.Client, error) {
				return redfish.NewPinnedClient(endpoint, username, password, pin, time.Second)
			}},
		Kinds: map[string]site.Kind{Kind: Reset{Within: 400 * time.Millisecond, Poll: 10 * time.Millisecond}}}
}

func assignment(b *bmc) site.Assignment {
	inputs, _ := json.Marshal(ops.DeviceBMCResetSpec{OperationEnvelope: ops.OperationEnvelope{Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "the BMC stopped answering"}}}, ExpectedSystemUUID: uuid})
	sum := sha256.Sum256(inputs)
	return site.Assignment{Device: device, Operation: ops.OperationReference{Kind: Kind, Name: "server-example-001-bmcreset-a"}, Fence: 1,
		AdmittedAt: time.Now(), Deadline: time.Now().Add(time.Minute), InputDigest: "sha256:" + hex.EncodeToString(sum[:]), Inputs: inputs,
		Snapshot: ops.DeviceSnapshot{BMCEndpoint: b.server.URL, SystemUUID: uuid, BMCPublicKeySHA256: b.pin(), Extra: map[string]string{custody.SnapshotSystemID: "A"}}}
}

func decoded(t *testing.T, result custody.SiteResult) ops.BMCResetEvidence {
	t.Helper()
	kind := custody.DeviceBMCResetKind()
	canonical, err := kind.Evidence(&ops.DeviceBMCReset{}, result.Evidence)
	if err != nil {
		t.Fatalf("the coordinator would refuse the evidence %s: %v", result.Evidence, err)
	}
	if proves := kind.ProvesSuccess(&ops.DeviceBMCReset{}, canonical) == nil; proves != (result.Phase == ops.PhaseSucceeded) {
		t.Fatalf("phase %s, and the evidence proves success: %v", result.Phase, proves)
	}
	var evidence ops.BMCResetEvidence
	if err := json.Unmarshal(canonical, &evidence); err != nil {
		t.Fatal(err)
	}
	return evidence
}

func TestOneResetIsSentAndProven(t *testing.T) {
	for name, c := range map[string]struct {
		setup  func(*bmc)
		before ops.BMCSystemState
		sent   ops.ManagerResetType
		proof  ops.BMCResetProof
	}{
		"a hung BMC":                     {func(b *bmc) { b.hung = true }, ops.BMCSystemUnanswered, ops.ManagerForceRestart, ops.BMCResetObservedOutage},
		"a hung BMC back before a read":  {func(b *bmc) { b.hung, b.outage = true, 0 }, ops.BMCSystemUnanswered, ops.ManagerForceRestart, ops.BMCResetSystemRecovered},
		"a BMC that answers":             {func(*bmc) {}, ops.BMCSystemAnswered, ops.ManagerForceRestart, ops.BMCResetObservedOutage},
		"a graceful restart is offered":  {func(b *bmc) { b.types = []string{"ForceRestart", "GracefulRestart"} }, ops.BMCSystemAnswered, ops.ManagerGracefulRestart, ops.BMCResetObservedOutage},
		"the BMC drops before answering": {func(b *bmc) { b.hung, b.dropAnswer = true, true }, ops.BMCSystemUnanswered, ops.ManagerForceRestart, ops.BMCResetObservedOutage},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBMC(t)
			c.setup(b)
			result, err := runner(b).Run(context.Background(), assignment(b))
			if err != nil {
				t.Fatal(err)
			}
			if result.Phase != ops.PhaseSucceeded || b.count() != 1 {
				t.Fatalf("result = %+v, %d resets", result, b.count())
			}
			if evidence := decoded(t, result); evidence.SystemBefore != c.before || evidence.ResetType != c.sent || evidence.Proof != c.proof {
				t.Fatalf("evidence = %s", result.Evidence)
			}
		})
	}
}

func TestARefusalSendsNothing(t *testing.T) {
	for name, c := range map[string]struct {
		setup  func(*bmc)
		reason string
	}{
		"media inserted":                     {func(b *bmc) { b.inserted = true }, custody.ReasonBMCBusy},
		"the manager names another server":   {func(b *bmc) { b.hung, b.serves = true, "/redfish/v1/Systems/B" }, custody.ReasonBMCManagerUnproven},
		"no restart the site can send":       {func(b *bmc) { b.types = []string{"ResetAll"} }, custody.ReasonResetTypeNotOffered},
		"another server behind the endpoint": {func(b *bmc) { b.uuid = otherUUID }, custody.ReasonDeviceIdentityMismatch},
		"a BMC that answers nothing":         {func(b *bmc) { b.down = 1000 }, custody.ReasonBMCUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBMC(t)
			c.setup(b)
			result, err := runner(b).Run(context.Background(), assignment(b))
			if err != nil {
				t.Fatal(err)
			}
			if result.Phase != ops.PhaseFailed || result.Reason != c.reason || b.count() != 0 || len(result.Evidence) != 0 {
				t.Fatalf("result = %+v, %d resets", result, b.count())
			}
			requireDeclared(t, result.Reason)
		})
	}
}

func TestAResetOnlyForAHungBMCLeavesOneThatAnswersAlone(t *testing.T) {
	for _, hung := range []bool{false, true} {
		b := newBMC(t)
		b.hung = hung
		work := assignment(b)
		var spec ops.DeviceBMCResetSpec
		if err := json.Unmarshal(work.Inputs, &spec); err != nil {
			t.Fatal(err)
		}
		spec.OnlyIfHung = true
		work.Inputs, _ = json.Marshal(spec)
		sum := sha256.Sum256(work.Inputs)
		work.InputDigest = "sha256:" + hex.EncodeToString(sum[:])
		result, err := runner(b).Run(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		if hung && (result.Phase != ops.PhaseSucceeded || b.count() != 1) || !hung && (result.Reason != custody.ReasonBMCAnswered || b.count() != 0) {
			t.Fatalf("hung %v: result = %+v, %d resets", hung, result, b.count())
		}
		if !hung {
			requireDeclared(t, result.Reason)
		}
	}
}

func TestAnUnprovenResetFailsWithWhatWasSent(t *testing.T) {
	for name, c := range map[string]struct {
		setup  func(*bmc)
		reason string
	}{
		"the System stays hung":          {func(b *bmc) { b.hung, b.recovers = true, false }, custody.ReasonBMCSystemUnanswered},
		"the BMC never went away":        {func(b *bmc) { b.outage = 0 }, custody.ReasonBMCResetUnproven},
		"the BMC misses one read":        {func(b *bmc) { b.outage = 1 }, custody.ReasonBMCResetUnproven},
		"the BMC refuses the reset":      {func(b *bmc) { b.status = http.StatusBadRequest }, custody.ReasonResetTypeNotOffered},
		"another server answers instead": {func(b *bmc) { b.after = otherUUID }, custody.ReasonDeviceIdentityMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBMC(t)
			c.setup(b)
			result, err := runner(b).Run(context.Background(), assignment(b))
			if err != nil {
				t.Fatal(err)
			}
			if result.Phase != ops.PhaseFailed || result.Reason != c.reason || b.count() != 1 {
				t.Fatalf("result = %+v, %d resets", result, b.count())
			}
			if evidence := decoded(t, result); evidence.RequestSentAt == nil {
				t.Fatalf("evidence = %s", result.Evidence)
			}
			requireDeclared(t, result.Reason)
		})
	}
}

func TestIPMITakesOverOnlyWhereRedfishCannotReset(t *testing.T) {
	for name, c := range map[string]struct {
		setup  func(*bmc)
		off    bool
		method ops.BMCResetMethod
		hung   bool
		fails  error
		reason string
		sends  int
		posts  int
	}{
		"Redfish refuses everyone":                {setup: func(b *bmc) { b.stuck = true }, sends: 1},
		"Redfish drops every request":             {setup: func(b *bmc) { b.down = 1000 }, reason: custody.ReasonBMCUnavailable},
		"it drops them and IPMI is asked for":     {setup: func(b *bmc) { b.down = 1000 }, method: ops.BMCResetIPMI, sends: 1},
		"it drops them and Fleet asks for IPMI":   {setup: func(b *bmc) { b.down = 1000 }, method: ops.BMCResetIPMI, hung: true, reason: custody.ReasonBMCUnavailable},
		"Fleet asks for IPMI on a stuck BMC":      {setup: func(b *bmc) { b.stuck = true }, method: ops.BMCResetIPMI, hung: true, sends: 1},
		"Redfish refuses the reset":               {setup: func(b *bmc) { b.hung, b.status = true, http.StatusBadRequest }, sends: 1, posts: 1},
		"Redfish offers no restart":               {setup: func(b *bmc) { b.hung, b.types = true, []string{"ResetAll"} }, sends: 1},
		"IPMI is asked for":                       {setup: func(b *bmc) { b.hung = true }, method: ops.BMCResetIPMI, sends: 1},
		"Redfish can reset":                       {setup: func(b *bmc) { b.hung = true }, posts: 1},
		"only Redfish is asked for":               {setup: func(b *bmc) { b.hung, b.status = true, http.StatusBadRequest }, method: ops.BMCResetRedfish, reason: custody.ReasonResetTypeNotOffered, posts: 1},
		"IPMI is asked for at a site without it":  {setup: func(b *bmc) { b.hung = true }, off: true, method: ops.BMCResetIPMI, reason: custody.ReasonIPMINotAllowed},
		"Redfish refuses everyone, with no IPMI":  {setup: func(b *bmc) { b.stuck = true }, off: true, reason: custody.ReasonBMCUnavailable},
		"the manager serves another server":       {setup: func(b *bmc) { b.hung, b.serves = true, "/redfish/v1/Systems/B" }, method: ops.BMCResetIPMI, reason: custody.ReasonBMCManagerUnproven},
		"media is inserted":                       {setup: func(b *bmc) { b.hung, b.inserted = true, true }, method: ops.BMCResetIPMI, reason: custody.ReasonBMCBusy},
		"another server answers at this endpoint": {setup: func(b *bmc) { b.uuid = otherUUID }, method: ops.BMCResetIPMI, reason: custody.ReasonDeviceIdentityMismatch},
		"the key changes before the checks":       {setup: func(b *bmc) { b.hung, b.rekeyAfter = true, system }, reason: custody.ReasonPublicKeyMismatch},
		"the key changes during the idle check":   {setup: func(b *bmc) { b.hung, b.rekeyAfter = true, manager+"/VirtualMedia/CD" }, reason: custody.ReasonPublicKeyMismatch},
		"the key changes before the reset":        {setup: func(b *bmc) { b.hung, b.rekeyAfter = true, tasks }, reason: custody.ReasonPublicKeyMismatch},
		"the key changes and IPMI is asked for":   {setup: func(b *bmc) { b.hung, b.rekeyAfter = true, system }, method: ops.BMCResetIPMI, reason: custody.ReasonPublicKeyMismatch},
		"the login fails":                         {setup: func(b *bmc) { b.stuck = true }, fails: ipmi.ErrLogin, reason: custody.ReasonIPMIResetNotSent, sends: 1},
		"the password is too long":                {setup: func(b *bmc) { b.stuck = true }, fails: ipmi.ErrCredential, reason: custody.ReasonIPMIResetNotSent, sends: 1},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBMC(t)
			c.setup(b)
			r := runner(b)
			access := r.Access.(site.RedfishAccess)
			sends := 0
			if !c.off {
				access.ColdReset = func(_ context.Context, endpoint, username, password string) error {
					sends++
					if endpoint != b.server.URL || username != "operator" || password != "synthetic-secret" {
						t.Errorf("IPMI was sent to %s as %s", endpoint, username)
					}
					if c.fails == nil {
						b.mu.Lock()
						defer b.mu.Unlock()
						b.hung, b.stuck, b.down = false, false, 2
					}
					return c.fails
				}
			}
			r.Access = access
			work := assignment(b)
			var spec ops.DeviceBMCResetSpec
			if err := json.Unmarshal(work.Inputs, &spec); err != nil {
				t.Fatal(err)
			}
			spec.Method, spec.OnlyIfHung = c.method, c.hung
			work.Inputs, _ = json.Marshal(spec)
			sum := sha256.Sum256(work.Inputs)
			work.InputDigest = "sha256:" + hex.EncodeToString(sum[:])
			result, err := r.Run(context.Background(), work)
			if err != nil {
				t.Fatal(err)
			}
			if sends != c.sends || b.count() != c.posts || result.Reason != c.reason || (result.Phase == ops.PhaseSucceeded) != (c.reason == "") {
				t.Fatalf("result = %+v, %d over IPMI, %d over Redfish", result, sends, b.count())
			}
			if c.reason != "" {
				requireDeclared(t, result.Reason)
				return
			}
			want := ops.BMCResetRedfish
			if c.sends != 0 {
				want = ops.BMCResetIPMI
			}
			if evidence := decoded(t, result); evidence.Method != want {
				t.Fatalf("evidence = %s", result.Evidence)
			}
		})
	}
}

type countedCredentials struct {
	credentials
	reads *int
}

func (c countedCredentials) Lookup(ctx context.Context, device string) (bmcdiscovery.Credential, bool, error) {
	*c.reads++
	return c.credentials.Lookup(ctx, device)
}

func TestAResetReachesOnlyABMCInsideTheSitesNetworks(t *testing.T) {
	outside, inside := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	for name, c := range map[string]struct {
		networks []netip.Prefix
		method   ops.BMCResetMethod
		says     string
	}{
		"outside, any method": {networks: outside, says: "outside this site's management networks"},
		"outside, Redfish":    {networks: outside, method: ops.BMCResetRedfish, says: "outside this site's management networks"},
		"outside, IPMI":       {networks: outside, method: ops.BMCResetIPMI, says: "outside this site's management networks"},
		"unset, any method":   {says: "no BMC management networks configured"},
		"unset, IPMI":         {method: ops.BMCResetIPMI, says: "no BMC management networks configured"},
		"inside, Redfish":     {networks: inside, method: ops.BMCResetRedfish},
		"inside, IPMI":        {networks: inside, method: ops.BMCResetIPMI},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBMC(t)
			b.hung = true
			r := runner(b)
			reads, sends := 0, 0
			access := r.Access.(site.RedfishAccess)
			access.Credentials = countedCredentials{credentials{pin: b.pin()}, &reads}
			access.Networks, access.RequireNetworks = c.networks, true
			access.ColdReset = func(context.Context, string, string, string) error {
				sends++
				b.mu.Lock()
				defer b.mu.Unlock()
				b.hung, b.down = false, b.outage
				return nil
			}
			r.Access = access
			work := assignment(b)
			var spec ops.DeviceBMCResetSpec
			if err := json.Unmarshal(work.Inputs, &spec); err != nil {
				t.Fatal(err)
			}
			spec.Method = c.method
			work.Inputs, _ = json.Marshal(spec)
			sum := sha256.Sum256(work.Inputs)
			work.InputDigest = "sha256:" + hex.EncodeToString(sum[:])
			result, err := r.Run(context.Background(), work)
			if err != nil {
				t.Fatal(err)
			}
			if c.says == "" {
				overIPMI, overRedfish := 0, 1
				if c.method == ops.BMCResetIPMI {
					overIPMI, overRedfish = 1, 0
				}
				if result.Phase != ops.PhaseSucceeded || sends != overIPMI || b.count() != overRedfish {
					t.Fatalf("result = %+v, %d over IPMI, %d over Redfish", result, sends, b.count())
				}
				return
			}
			b.mu.Lock()
			defer b.mu.Unlock()
			if result.Phase != ops.PhaseFailed || result.Reason != site.ReasonNotEnrolled || !strings.Contains(result.Message, c.says) {
				t.Errorf("result = %+v", result)
			}
			if reads != 0 || b.requests != 0 || sends != 0 {
				t.Errorf("%d credential reads, %d Redfish requests and %d IPMI sends", reads, b.requests, sends)
			}
			requireDeclared(t, result.Reason)
		})
	}
}

func TestARestartedSiteNeverSendsTheResetAgain(t *testing.T) {
	b := newBMC(t)
	work := assignment(b)
	r := runner(b)
	if err := r.Begun.Begin(context.Background(), work); err != nil {
		t.Fatal(err)
	}
	result, err := r.Run(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Reason != site.ReasonStep || !strings.Contains(result.Message, "outcome is unknown") || b.count() != 0 {
		t.Fatalf("result = %+v, %d resets", result, b.count())
	}
}

func TestAStoppedRunObservesInsteadOfSendingAgain(t *testing.T) {
	b := newBMC(t)
	b.hung, b.recovers = true, false
	work := assignment(b)
	r := runner(b)
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		for b.count() == 0 {
			time.Sleep(time.Millisecond)
		}
		stop()
	}()
	if _, err := r.Run(ctx, work); err == nil {
		t.Fatal("a stopped run stored a result")
	}
	b.mu.Lock()
	b.hung = false
	b.mu.Unlock()
	result, err := r.Run(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseSucceeded || b.count() != 1 || decoded(t, result).SystemBefore != ops.BMCSystemUnanswered {
		t.Fatalf("result = %+v, %d resets", result, b.count())
	}
}

func requireDeclared(t *testing.T, reason string) {
	t.Helper()
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if !registry.Declared(Kind, reason, custody.RaisedByWorker) {
		t.Fatalf("%s is not declared for the worker", reason)
	}
}

func TestIPMINeverInterruptsWhatRedfishShowsInUse(t *testing.T) {
	noRestart := func(b *bmc) { b.hung, b.types = true, []string{"ResetAll"} }
	noAction := func(b *bmc) { b.hung, b.noAction = true, true }
	noManager := func(b *bmc) { b.hung, b.fails = true, map[string]int{manager: http.StatusInternalServerError} }
	noSystem := func(b *bmc) { b.fails = map[string]int{system: http.StatusUnauthorized} }
	running := func(b *bmc) { b.tasks = []string{"Completed", "Running"} }
	const unreadable = http.StatusInternalServerError
	for name, c := range map[string]struct {
		setup []func(*bmc)
		sends bool
	}{
		"no restart offered, a task runs":           {setup: []func(*bmc){noRestart, running}},
		"no restart offered, an update runs":        {setup: []func(*bmc){noRestart, func(b *bmc) { b.updating = true }}},
		"no restart offered, media inserted":        {setup: []func(*bmc){noRestart, func(b *bmc) { b.inserted = true }}},
		"no reset action, media inserted":           {setup: []func(*bmc){noAction, func(b *bmc) { b.inserted = true }}},
		"the manager is unreadable, a task runs":    {setup: []func(*bmc){noManager, running}},
		"the System refuses the site, a task runs":  {setup: []func(*bmc){noSystem, running}},
		"another task is unreadable, a task runs":   {setup: []func(*bmc){noRestart, running, func(b *bmc) { b.fails = map[string]int{tasks + "/Tasks/0": unreadable} }}},
		"the media is unreadable, a task runs":      {setup: []func(*bmc){noRestart, running, func(b *bmc) { b.fails = map[string]int{manager + "/VirtualMedia": unreadable} }}},
		"no restart offered, every task has ended":  {setup: []func(*bmc){noRestart, func(b *bmc) { b.tasks = []string{"Completed"} }}, sends: true},
		"no restart offered, the tasks unreadable":  {setup: []func(*bmc){noRestart, func(b *bmc) { b.fails = map[string]int{tasks: unreadable} }}, sends: true},
		"the manager and the tasks are unreadable":  {setup: []func(*bmc){noManager, func(b *bmc) { b.fails[tasks] = unreadable }}, sends: true},
		"the manager is unreadable, no task exists": {setup: []func(*bmc){noManager}, sends: true},
	} {
		for _, method := range []ops.BMCResetMethod{"", ops.BMCResetIPMI} {
			t.Run(name+", method "+string(method), func(t *testing.T) {
				b := newBMC(t)
				for _, setup := range c.setup {
					setup(b)
				}
				r := runner(b)
				access := r.Access.(site.RedfishAccess)
				sends := 0
				access.ColdReset = func(context.Context, string, string, string) error {
					sends++
					b.mu.Lock()
					defer b.mu.Unlock()
					b.hung, b.fails, b.down = false, nil, 2
					return nil
				}
				r.Access = access
				work := assignment(b)
				var spec ops.DeviceBMCResetSpec
				if err := json.Unmarshal(work.Inputs, &spec); err != nil {
					t.Fatal(err)
				}
				spec.Method = method
				work.Inputs, _ = json.Marshal(spec)
				sum := sha256.Sum256(work.Inputs)
				work.InputDigest = "sha256:" + hex.EncodeToString(sum[:])
				result, err := r.Run(context.Background(), work)
				if err != nil {
					t.Fatal(err)
				}
				if c.sends {
					if result.Phase != ops.PhaseSucceeded || sends != 1 {
						t.Fatalf("result = %+v, %d over IPMI", result, sends)
					}
					return
				}
				if result.Reason != custody.ReasonBMCBusy || sends != 0 || b.count() != 0 {
					t.Fatalf("result = %+v, %d over IPMI, %d over Redfish", result, sends, b.count())
				}
			})
		}
	}
}
