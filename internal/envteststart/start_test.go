package envteststart

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// fake writes a server binary that records each start in the returned file,
// as the process ID and the arguments, and then runs body. In body, $starts is
// the number of this start and $real is the real binary.
func fake(t *testing.T, name, body string) (path, record string) {
	t.Helper()
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	dir := t.TempDir()
	path, record = filepath.Join(dir, name), filepath.Join(dir, "starts")
	script := fmt.Sprintf(`#!/bin/sh
real='%s'
[ "$1" = --help ] && exec "$real" --help
echo "$$ $*" >> '%s'
starts=$(($(wc -l < '%s')))
%s
`, filepath.Join(assets, name), record, record, body)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, record
}

type started struct {
	pid  int
	args string
}

func (s started) flag(t *testing.T, name string) string {
	t.Helper()
	match := regexp.MustCompile(`--` + name + `=(\S+)`).FindStringSubmatch(s.args)
	if match == nil {
		t.Fatalf("no --%s in %q", name, s.args)
	}
	return match[1]
}

func starts(t *testing.T, record string) []started {
	t.Helper()
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var all []started
	for line := range strings.Lines(string(data)) {
		pid, args, _ := strings.Cut(strings.TrimSpace(line), " ")
		number, err := strconv.Atoi(pid)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, started{pid: number, args: args})
	}
	return all
}

func gone(t *testing.T, servers ...started) {
	t.Helper()
	for _, server := range servers {
		if err := syscall.Kill(server.pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("process %d is still there: %v", server.pid, err)
		}
	}
}

func removed(t *testing.T, directories ...string) {
	t.Helper()
	for _, directory := range directories {
		if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", directory, err)
		}
	}
}

func serves(t *testing.T, environment *envtest.Environment) {
	t.Helper()
	api, err := client.New(environment.Config, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.Get(t.Context(), client.ObjectKey{Name: "default"}, &corev1.Namespace{}); err != nil {
		t.Fatal(err)
	}
}

func TestADatabaseThatFailsOnceIsStartedAgainElsewhere(t *testing.T) {
	path, record := fake(t, "etcd", `[ "$starts" = 1 ] && { echo "bind: address already in use" >&2; exit 1; }
exec "$real" "$@"`)
	environment := &envtest.Environment{ControlPlane: envtest.ControlPlane{Etcd: &envtest.Etcd{Path: path}}}
	if _, err := Start(environment); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	serves(t, environment)

	etcds := starts(t, record)
	// A slow machine may need more than the one extra attempt.
	if len(etcds) < 2 {
		t.Fatalf("etcd was started %d times, want at least 2", len(etcds))
	}
	for _, flag := range []string{"listen-client-urls", "listen-peer-urls", "data-dir"} {
		if first, second := etcds[0].flag(t, flag), etcds[1].flag(t, flag); first == second {
			t.Errorf("both attempts used --%s=%s", flag, first)
		}
	}
	removed(t, etcds[0].flag(t, "data-dir"))

	if err := environment.Stop(); err != nil {
		t.Fatal(err)
	}
	gone(t, etcds...)
	removed(t, etcds[len(etcds)-1].flag(t, "data-dir"))
}

// The first API server hangs and ignores the request to end, so it has to be
// killed, and the database that did start for it has to go too.
func TestAHalfStartedAttemptIsStoppedBeforeTheNext(t *testing.T) {
	etcdPath, etcdRecord := fake(t, "etcd", `exec "$real" "$@"`)
	apiPath, apiRecord := fake(t, "kube-apiserver", `[ "$starts" = 1 ] && { trap '' TERM; while :; do sleep 1; done; }
kill -0 "$(head -n 1 '`+filepath.Dir(etcdPath)+`/starts' | cut -d ' ' -f 1)" 2>/dev/null && echo "the first etcd still runs" >> "$0.overlap"
exec "$real" "$@"`)
	environment := &envtest.Environment{
		ControlPlane:             envtest.ControlPlane{Etcd: &envtest.Etcd{Path: etcdPath}, APIServer: &envtest.APIServer{Path: apiPath}},
		ControlPlaneStartTimeout: 10 * time.Second,
		ControlPlaneStopTimeout:  3 * time.Second,
	}
	if _, err := Start(environment); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	serves(t, environment)

	etcds, apis := starts(t, etcdRecord), starts(t, apiRecord)
	if len(etcds) < 2 || len(apis) < 2 {
		t.Fatalf("etcd was started %d times and the API server %d times, want at least 2 of each", len(etcds), len(apis))
	}
	gone(t, etcds[0], apis[0])
	removed(t, etcds[0].flag(t, "data-dir"), apis[0].flag(t, "cert-dir"), apiPath+".overlap")
	if first, second := apis[0].flag(t, "secure-port"), apis[1].flag(t, "secure-port"); first == second {
		t.Errorf("both attempts used port %s", first)
	}
}

func TestAServerThatNeverStartsFailsWithItsOwnOutput(t *testing.T) {
	path, record := fake(t, "kube-apiserver", `echo "synthetic failure $starts" >&2; exit 1`)
	etcdPath, etcdRecord := fake(t, "etcd", `exec "$real" "$@"`)
	environment := &envtest.Environment{ControlPlane: envtest.ControlPlane{Etcd: &envtest.Etcd{Path: etcdPath}, APIServer: &envtest.APIServer{Path: path}}}
	config, err := Start(environment)
	if err == nil {
		_ = environment.Stop()
		t.Fatal("a server that never started was reported as started")
	}
	if config != nil {
		t.Error("a failed start returned a config")
	}
	apis, etcds := starts(t, record), starts(t, etcdRecord)
	// On a slow machine the real etcd may fail an attempt too, and then that
	// attempt does not reach the API server.
	const noEtcd = "timeout waiting for process etcd"
	if len(etcds) != attempts || len(apis)+strings.Count(err.Error(), noEtcd) != attempts {
		t.Fatalf("the API server was started %d times and etcd %d times, want %d less the attempts etcd failed: %v", len(apis), len(etcds), attempts, err)
	}
	output := fmt.Sprintf("kube-apiserver wrote:\nsynthetic failure %d", len(apis))
	if strings.Contains(err.Error(), fmt.Sprintf("attempt %d: %s", attempts, noEtcd)) {
		output = "etcd wrote:\n"
	}
	for _, want := range []string{output, fmt.Sprintf("attempt %d:", attempts)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
	gone(t, append(apis, etcds...)...)
	for _, etcd := range etcds {
		removed(t, etcd.flag(t, "data-dir"))
	}
}

// A failure after both servers were ready is the caller's to see: the servers
// are not started again.
func TestAFailureAfterTheStartIsNotTriedAgain(t *testing.T) {
	path, record := fake(t, "etcd", `exec "$real" "$@"`)
	environment := &envtest.Environment{
		ControlPlane:          envtest.ControlPlane{Etcd: &envtest.Etcd{Path: path}},
		CRDDirectoryPaths:     []string{filepath.Join(t.TempDir(), "missing")},
		ErrorIfCRDPathMissing: true,
	}
	if _, err := Start(environment); err == nil || !strings.Contains(err.Error(), "unable to install CRDs") {
		_ = environment.Stop()
		t.Fatalf("Start returned %v, want the CRD failure", err)
	}
	etcds := starts(t, record)
	if len(etcds) != 1 {
		t.Fatalf("etcd was started %d times, want 1", len(etcds))
	}
	gone(t, etcds...)
}

// The API server becomes ready and then dies at once. Start may see that or
// miss it, but it must not replace the server.
func TestACrashAfterTheStartIsNotHidden(t *testing.T) {
	path, record := fake(t, "kube-apiserver", `"$real" "$@" & server=$!
port=$(echo "$*" | sed 's/.*--secure-port=\([0-9]*\).*/\1/')
until curl -ksf "https://127.0.0.1:$port/healthz" >/dev/null; do sleep 0.05; done
sleep 2
echo "synthetic crash" >&2
kill -9 "$server"; wait "$server"; exit 2`)
	environment := &envtest.Environment{ControlPlane: envtest.ControlPlane{APIServer: &envtest.APIServer{Path: path}}}
	_, err := Start(environment)
	t.Cleanup(func() { _ = environment.Stop() })
	if err == nil {
		api, err := client.New(environment.Config, client.Options{})
		for deadline := time.Now().Add(30 * time.Second); err == nil; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the crashed server still answers")
			}
			err = api.Get(t.Context(), client.ObjectKey{Name: "default"}, &corev1.Namespace{})
		}
	}
	if apis := starts(t, record); len(apis) != 1 {
		t.Fatalf("the API server was started %d times, want 1", len(apis))
	}
}
