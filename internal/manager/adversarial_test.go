package manager

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
)

func TestInitialDependencyAddRetriesFirstListFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	class := &fleetv1.MachineClass{ObjectMeta: metav1.ObjectMeta{Name: "class", UID: "class-uid"}}
	claim := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "claim", UID: "claim-uid"}, Spec: fleetv1.MachineSpec{MachineClassRef: fleetv1.LocalReference{Name: "class"}}}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(class, claim).
		WithIndex(&fleetv1.Machine{}, IndexClaimClassName, func(object client.Object) []string {
			return []string{object.(*fleetv1.Machine).Spec.MachineClassRef.Name}
		}).Build()
	reader := &failFirstListReader{Reader: base, remaining: 1}
	project := testProject("milo", "project")
	mappers := Mappers{Reader: reader, Project: project}
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[RouteRequest]())
	typedRouteMap(mappers.Route(RouteClass)).Create(context.Background(), event.TypedCreateEvent[client.Object]{Object: class, IsInInitialList: true}, queue)
	route, shutdown := queue.Get()
	if shutdown {
		t.Fatal("initial Add did not enqueue route work")
	}
	queue.Done(route)
	queue.ShutDown()
	called := 0
	verifier := ProjectVerifierFunc(func(context.Context, controller.ProjectIdentity) error { return nil })
	reconciler := RouteReconciler{Project: project, Verifier: verifier, Mappers: mappers, Handler: HandlerFunc(func(context.Context, ProjectRequest) Outcome { called++; return Outcome{} })}
	if _, err := reconciler.Reconcile(context.Background(), route); err == nil || called != 0 {
		t.Fatalf("first route err=%v called=%d", err, called)
	}
	if _, err := reconciler.Reconcile(context.Background(), route); err != nil || called != 1 {
		t.Fatalf("recovered route err=%v called=%d", err, called)
	}
}

func TestProjectVerifierBlocksHandlers(t *testing.T) {
	project := testProject("milo", "project")
	request := ProjectRequest{AuthorityID: "milo", ProjectUID: "project", Namespace: "default", Name: "claim", UID: "uid"}
	called := false
	reconciler := ProjectReconciler{Project: project, Verifier: ProjectVerifierFunc(func(context.Context, controller.ProjectIdentity) error { return errors.New("stale project") }), Handler: HandlerFunc(func(context.Context, ProjectRequest) Outcome { called = true; return Outcome{} })}
	if _, err := reconciler.Reconcile(context.Background(), request); err == nil || called {
		t.Fatalf("err=%v called=%t", err, called)
	}
	reconciler.Verifier = ProjectVerifierFunc(func(context.Context, controller.ProjectIdentity) error { return ErrEventWiringUnavailable })
	if result, err := reconciler.Reconcile(context.Background(), request); !errors.Is(err, ErrEventWiringUnavailable) || result.Requeue || result.RequeueAfter != 0 || called {
		t.Fatalf("unwired verifier result=%#v err=%v called=%t", result, err, called)
	}
}

func TestRouteVerifierUnavailableRetriesExactEvent(t *testing.T) {
	project := testProject("milo", "project")
	route := RouteRequest{AuthorityID: "milo", ProjectUID: project.UID, Kind: RouteClass, Name: "class", UID: "class-uid"}
	reconciler := RouteReconciler{Project: project, Verifier: ProjectVerifierFunc(func(context.Context, controller.ProjectIdentity) error { return ErrEventWiringUnavailable }), Handler: HandlerFunc(func(context.Context, ProjectRequest) Outcome { t.Fatal("handler ran without wiring"); return Outcome{} })}
	if result, err := reconciler.Reconcile(context.Background(), route); !errors.Is(err, ErrEventWiringUnavailable) || result.Requeue || result.RequeueAfter != 0 {
		t.Fatalf("unwired route result=%#v err=%v", result, err)
	}
}

func TestInstallationClaimIndexIncludesNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	left := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "left", Name: "install", UID: "left-install"}, Spec: fleetv1.InstallationSpec{MachineRef: fleetv1.MachineReference{Name: "claim"}}}
	right := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "right", Name: "install", UID: "right-install"}, Spec: fleetv1.InstallationSpec{MachineRef: fleetv1.MachineReference{Name: "claim"}}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(left, right).
		WithIndex(&fleetv1.Installation{}, IndexInstallationClaim, func(object client.Object) []string {
			installation := object.(*fleetv1.Installation)
			return []string{installation.Namespace + "/" + installation.Spec.MachineRef.Name}
		}).Build()
	claim := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "left", Name: "claim", UID: "claim-uid"}}
	requests, err := (Mappers{Reader: kube, Project: testProject("milo", "project")}).installationsForClaimE(context.Background(), claim)
	if err != nil || len(requests) != 1 || requests[0].UID != left.UID {
		t.Fatalf("requests=%v err=%v", requests, err)
	}
}

func TestInstallationEventRoutesOnlySameNamespaceInitialReference(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	left := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "left", Name: "claim", UID: "left-claim"}, Spec: fleetv1.MachineSpec{InitialInstallationRef: &fleetv1.LocalReference{Name: "bootstrap"}}}
	right := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "right", Name: "claim", UID: "right-claim"}, Spec: fleetv1.MachineSpec{InitialInstallationRef: &fleetv1.LocalReference{Name: "bootstrap"}}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(left, right).
		WithIndex(&fleetv1.Machine{}, IndexClaimInstallation, func(object client.Object) []string {
			claim := object.(*fleetv1.Machine)
			return []string{claim.Namespace + "/" + claim.Spec.InitialInstallationRef.Name}
		}).Build()
	project := testProject("milo", "project")
	mapper := Mappers{Reader: kube, Project: project}
	installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "left", Name: "bootstrap", UID: "installation"}}
	routes := mapper.Route(RouteInstallation)(context.Background(), installation)
	requests, err := mapper.ResolveRoute(context.Background(), routes[0])
	if err != nil || len(requests) != 1 || requests[0].UID != left.UID {
		t.Fatalf("requests=%v err=%v", requests, err)
	}
}

func TestImageAndPredecessorEventsWakeTheInstallationsWaitingForThem(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	waiting := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "left", Name: "next", UID: "next-install"}, Spec: fleetv1.InstallationSpec{
		MachineRef: fleetv1.MachineReference{Name: "claim"}, ImageRef: fleetv1.LocalReference{Name: "image"}, ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "Installation", Name: "first"}}}
	other := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "right", Name: "next", UID: "other-install"}, Spec: waiting.Spec}
	first := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "left", Name: "first", UID: "first-install"}, Spec: fleetv1.InstallationSpec{
		MachineRef: fleetv1.MachineReference{Name: "claim"}, ImageRef: fleetv1.LocalReference{Name: "older-image"}, ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"}}}
	image := &fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Namespace: "left", Name: "image", UID: "image-uid"}}
	indexer := &fakeIndexer{builder: fake.NewClientBuilder().WithScheme(scheme).WithObjects(waiting, other, first, image)}
	if err := RegisterProjectIndexes(context.Background(), indexer); err != nil {
		t.Fatal(err)
	}
	mapper := Mappers{Reader: indexer.builder.Build(), Project: testProject("milo", "project")}
	for _, tt := range []struct {
		kind   RouteKind
		object client.Object
	}{
		{RouteImage, image},
		{RoutePredecessor, first},
	} {
		routes := mapper.Route(tt.kind)(context.Background(), tt.object)
		if len(routes) != 1 {
			t.Fatalf("%s routes = %v", tt.kind, routes)
		}
		requests, err := mapper.ResolveRoute(context.Background(), routes[0])
		if err != nil || len(requests) != 1 || requests[0].UID != waiting.UID {
			t.Fatalf("%s requests=%v err=%v", tt.kind, requests, err)
		}
	}
}

type fakeIndexer struct{ builder *fake.ClientBuilder }

func (f *fakeIndexer) IndexField(_ context.Context, object client.Object, field string, extract client.IndexerFunc) error {
	f.builder = f.builder.WithIndex(object, field, extract)
	return nil
}

// timeComparisons are the calls that compare two times with Time.After, which
// is no timer. Any other After is taken for one.
var timeComparisons = map[string]bool{
	"../staging/installation.go: installation.CreationTimestamp.After(deleted.Time)":                 true,
	"../staging/installation.go: found.CreationTimestamp.After(installation.CreationTimestamp.Time)": true,
	"../staging/login.go: grace.After(until)":                                                        true,
	"osstatus.go: ended.After(currentEnd)":                                                           true,
	"osstatus.go: attempt.endedAt.After(newest.endedAt)":                                             true,
}

// passedOnRetry is the one assignment to Requeue: the orphan check passes on,
// for a project's batch, the retry that settle asked for.
const passedOnRetry = "../staging/orphans.go: result.Requeue = result.Requeue || checked.Requeue"

func TestNoPollingASTAndManagerCacheConfiguration(t *testing.T) {
	fset := token.NewFileSet()
	for _, root := range guardedSources {
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			path := filepath.Join(root, entry.Name())
			file, parseErr := parser.ParseFile(fset, path, nil, 0)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			for _, decl := range file.Decls {
				retriesInProgress := false
				if function, ok := decl.(*ast.FuncDecl); ok && function.Name.Name == "settle" && filepath.Base(path) == "reconcilers.go" {
					retriesInProgress = true
				}
				ast.Inspect(decl, func(node ast.Node) bool {
					switch value := node.(type) {
					case *ast.CallExpr:
						if selector, ok := value.Fun.(*ast.SelectorExpr); ok {
							name := selector.Sel.Name
							after := name == "After" && !timeComparisons[path+": "+types.ExprString(value)]
							if name == "Tick" || after || name == "NewTimer" || name == "NewTicker" || strings.Contains(name, "Poll") || strings.Contains(name, "Until") {
								t.Errorf("%s contains forbidden timer/poll call %s", path, name)
							}
							if name == "NewManager" && !callHasCacheOption(value) {
								t.Errorf("%s constructs a manager without explicit Cache options", path)
							}
							if name == "New" {
								if pkg, ok := selector.X.(*ast.Ident); ok && (pkg.Name == "cache" || pkg.Name == "manager") {
									t.Errorf("%s bypasses the reviewed manager/cache constructor through %s.New", path, pkg.Name)
								}
							}
						}
					case *ast.AssignStmt:
						for index, target := range value.Lhs {
							selector, ok := target.(*ast.SelectorExpr)
							if !ok {
								continue
							}
							if selector.Sel.Name == "RequeueAfter" {
								t.Errorf("%s assigns RequeueAfter", fset.Position(target.Pos()))
							}
							if selector.Sel.Name == "Requeue" && (value.Tok != token.ASSIGN || len(value.Lhs) != len(value.Rhs) ||
								path+": "+types.ExprString(target)+" = "+types.ExprString(value.Rhs[index]) != passedOnRetry) {
								t.Errorf("%s assigns Requeue", fset.Position(target.Pos()))
							}
						}
					case *ast.CompositeLit:
						for _, element := range value.Elts {
							pair, ok := element.(*ast.KeyValueExpr)
							if !ok {
								continue
							}
							key, ok := pair.Key.(*ast.Ident)
							if !ok {
								continue
							}
							if key.Name == "RequeueAfter" && types.ExprString(pair.Value) != timedRetries[path] {
								t.Errorf("%s sets RequeueAfter to %s", path, types.ExprString(pair.Value))
							}
							if key.Name == "Requeue" && !retriesInProgress {
								if truth, ok := pair.Value.(*ast.Ident); ok && truth.Name == "true" {
									t.Errorf("%s sets Requeue true", path)
								}
							}
						}
					}
					return true
				})
			}
		}
	}
}

func callHasCacheOption(call *ast.CallExpr) bool {
	// ctrl.NewManager takes options second; projectdiscovery.NewManager takes
	// them third. Either way the options literal must set Cache explicitly.
	for _, arg := range call.Args[min(1, len(call.Args)):] {
		literal, ok := arg.(*ast.CompositeLit)
		if !ok {
			continue
		}
		for _, element := range literal.Elts {
			pair, ok := element.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := pair.Key.(*ast.Ident)
			if ok && key.Name == "Cache" {
				return true
			}
		}
	}
	return false
}

type failFirstListReader struct {
	client.Reader
	mu        sync.Mutex
	remaining int
}

func (r *failFirstListReader) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	r.mu.Lock()
	if r.remaining > 0 {
		r.remaining--
		r.mu.Unlock()
		return errors.New("injected list failure")
	}
	r.mu.Unlock()
	return r.Reader.List(ctx, list, options...)
}
