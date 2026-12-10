package httpsboot

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	privateBucket = "fleet-images"
	privateImage  = ImageStoreScheme + privateBucket + "/talos/metal-amd64.raw"
)

var privateBytes = bytes.Repeat([]byte("private os image "), 4096)

type fakeImages struct {
	mu      sync.Mutex
	buckets []string
	image   []byte
	status  int
	err     error
	gets    []http.Header
	hold    chan struct{}
}

type heldBody struct {
	hold <-chan struct{}
	body io.Reader
}

func (h *heldBody) Read(p []byte) (int, error) {
	<-h.hold
	return h.body.Read(p)
}

func (h *heldBody) Close() error { return nil }

func (f *fakeImages) Holds(location string) bool {
	bucket, _, ok := ParseStoreImage(location)
	for _, held := range f.buckets {
		if ok && held == bucket {
			return true
		}
	}
	return false
}

func (f *fakeImages) Get(_ context.Context, location string, header http.Header) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets = append(f.gets, header.Clone())
	if f.err != nil {
		return nil, f.err
	}
	if location != privateImage {
		return nil, errors.New("another image")
	}
	recorder := httptest.NewRecorder()
	if f.status != 0 {
		recorder.WriteHeader(f.status)
		return recorder.Result(), nil
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header = header.Clone()
	recorder.Header().Set("ETag", `"abc"`)
	http.ServeContent(recorder, request, "", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), bytes.NewReader(f.image))
	result := recorder.Result()
	result.ContentLength = int64(recorder.Body.Len())
	if f.hold != nil {
		result.Body = &heldBody{hold: f.hold, body: result.Body}
	}
	return result, nil
}

func (f *fakeImages) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.gets)
}

func newPrivateFixture(t *testing.T) (*installFixture, *fakeImages, OpenRequest) {
	t.Helper()
	images := &fakeImages{buckets: []string{privateBucket}, image: privateBytes}
	f := newInstallFixture(t, func(o *InstallOptions) { o.Images = images })
	request := f.defaultRequest()
	request.Config.Image.URL = privateImage
	if got := f.open(request); got.code != http.StatusOK {
		t.Fatalf("open: %d %s", got.code, got.body)
	}
	return f, images, request
}

func getImage(f *installFixture, capability string, from interface{ String() string }, header map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, WindowPath(capability, WindowOSImage), nil)
	request.RemoteAddr = from.String() + ":40000"
	for name, value := range header {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	f.boot.ServeHTTP(recorder, request)
	return recorder
}

func takeConfig(t *testing.T, f *installFixture, capability string) InstallConfig {
	t.Helper()
	got := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false)
	if got.code != http.StatusOK {
		t.Fatalf("config: %d", got.code)
	}
	config, err := DecodeInstallConfig(strings.NewReader(got.body))
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestPrivateImageIsServedOnlyToTheWindowsSource(t *testing.T) {
	f, images, request := newPrivateFixture(t)
	f.pin(request, installSource)
	capability := f.capability(installSource, installMACs[0])
	if got := getImage(f, capability, installSource, nil); got.Code != http.StatusNotFound {
		t.Fatalf("the image before the config was taken: %d", got.Code)
	}
	config := takeConfig(t, f, capability)
	if config.Image.URL != WindowImageURL(installBoot, capability) || config.Image.Digest != request.Config.Image.Digest {
		t.Fatalf("the served image is %+v", config.Image)
	}
	if strings.Contains(call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false).body, privateBucket) {
		t.Fatal("the served config names the private store")
	}
	other, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]*httptest.ResponseRecorder{
		"another source":     getImage(f, capability, otherSource, nil),
		"another capability": getImage(f, other, installSource, nil),
	} {
		if got.Code != http.StatusNotFound || got.Body.Len() > 0 && bytes.Contains(got.Body.Bytes(), privateBytes[:64]) {
			t.Errorf("%s: %d", name, got.Code)
		}
	}
	if images.count() != 0 {
		t.Fatalf("the store was read %d times for refused requests", images.count())
	}
	f.clock.Advance(InstallFetchWindow + time.Minute)
	got := getImage(f, capability, installSource, nil)
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), privateBytes) || got.Header().Get("Content-Length") == "" || got.Header().Get("ETag") != `"abc"` {
		t.Fatalf("the image after the fetch window: %d, %d bytes, %v", got.Code, got.Body.Len(), got.Header())
	}
	partial := getImage(f, capability, installSource, map[string]string{"Range": "bytes=100-", "If-Range": `"abc"`})
	if partial.Code != http.StatusPartialContent || !bytes.Equal(partial.Body.Bytes(), privateBytes[100:]) {
		t.Fatalf("a resumed image: %d, %d bytes", partial.Code, partial.Body.Len())
	}
	if last := images.gets[len(images.gets)-1]; last.Get("Range") != "bytes=100-" || last.Get("If-Range") != `"abc"` {
		t.Fatalf("the store was asked %v", last)
	}
	if f.routes()[RouteInstallImage] != 2 {
		t.Fatalf("deliveries %v", f.routes())
	}
}

func TestPrivateImageEndsWithTheInstall(t *testing.T) {
	for name, end := range map[string]func(*installFixture, OpenRequest, string){
		"failed status": func(f *installFixture, _ OpenRequest, capability string) {
			call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"failed","code":"image-digest-mismatch"}`), false)
		},
		"written status": func(f *installFixture, _ OpenRequest, capability string) {
			call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"written"}`), false)
		},
		"closed window": func(f *installFixture, request OpenRequest, _ string) { f.close(WindowKey(request.Operation)) },
		"report expiry": func(f *installFixture, _ OpenRequest, _ string) { f.clock.Advance(time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			f, images, request := newPrivateFixture(t)
			f.pin(request, installSource)
			capability := f.capability(installSource, installMACs[0])
			takeConfig(t, f, capability)
			if got := getImage(f, capability, installSource, nil); got.Code != http.StatusOK {
				t.Fatalf("the image during the install: %d", got.Code)
			}
			end(f, request, capability)
			before := images.count()
			if got := getImage(f, capability, installSource, nil); got.Code != http.StatusNotFound {
				t.Fatalf("the image after the end: %d", got.Code)
			}
			if images.count() != before {
				t.Fatal("the store was read after the end")
			}
		})
	}
}

func TestPrivateImageOpenRefusals(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	request.Config.Image.URL = privateImage
	if got := f.open(request); got.code != http.StatusBadRequest {
		t.Fatalf("an endpoint without a store: %d", got.code)
	}
	images := &fakeImages{buckets: []string{"other-bucket"}}
	f = newInstallFixture(t, func(o *InstallOptions) { o.Images = images })
	request = f.defaultRequest()
	request.Config.Image.URL = privateImage
	if got := f.open(request); got.code != http.StatusBadRequest {
		t.Fatalf("a bucket the endpoint does not read: %d", got.code)
	}
	if len(f.windows()) != 0 {
		t.Fatal("a refused open left a window")
	}
}

func TestPrivateImageStoreFailures(t *testing.T) {
	for name, set := range map[string]func(*fakeImages){
		"no answer": func(i *fakeImages) { i.err = errors.New("unreachable") },
		"forbidden": func(i *fakeImages) { i.status = http.StatusForbidden },
		"missing":   func(i *fakeImages) { i.status = http.StatusNotFound },
	} {
		t.Run(name, func(t *testing.T) {
			f, images, request := newPrivateFixture(t)
			f.pin(request, installSource)
			capability := f.capability(installSource, installMACs[0])
			takeConfig(t, f, capability)
			set(images)
			if got := getImage(f, capability, installSource, nil); got.Code != http.StatusBadGateway || got.Header().Get("Connection") != "close" {
				t.Fatalf("%d %v", got.Code, got.Header())
			}
		})
	}
}

func TestPrivateImageContract(t *testing.T) {
	for _, reference := range []string{
		privateImage + "@" + contractDigest,
		"gs://abc/a@" + contractDigest,
	} {
		if location, digest, err := ParseOSImage(reference); err != nil || !strings.HasPrefix(location, ImageStoreScheme) || digest != contractDigest {
			t.Errorf("%s: %q %q %v", reference, location, digest, err)
		}
	}
	for _, reference := range []string{
		"gs://ab/a@" + contractDigest,
		"gs://Fleet-images/a@" + contractDigest,
		"gs://fleet-images/@" + contractDigest,
		"gs://fleet-images@" + contractDigest,
		"gs://fleet-images/a/../b@" + contractDigest,
		"gs://fleet-images/a//b@" + contractDigest,
		"gs://fleet-images/a b@" + contractDigest,
		"gs://fleet-images/a?x=1@" + contractDigest,
		"gs://fleet-images/a%2fb@" + contractDigest,
		"gs://fleet-images/" + strings.Repeat("a", 1025) + "@" + contractDigest,
		"gcs://fleet-images/a@" + contractDigest,
	} {
		if _, _, err := ParseOSImage(reference); err == nil {
			t.Errorf("%s was accepted", reference)
		}
	}
	f := newInstallFixture(t)
	config := f.defaultRequest().Config
	config.Image.URL = privateImage
	if err := config.ValidateRendered(); err != nil {
		t.Fatalf("the worker's config with a private image: %v", err)
	}
	served := config
	served.Status = &StatusConfig{URL: StatusURL(installBoot, contractCap)}
	if err := served.Validate(); err == nil {
		t.Fatal("a served config naming the private store validated")
	}
	rewritten := config.WithStatus(installBoot, contractCap)
	if rewritten.Image.URL != WindowImageURL(installBoot, contractCap) || rewritten.Validate() != nil {
		t.Fatalf("the served config: %+v %v", rewritten.Image, rewritten.Validate())
	}
	public := f.defaultRequest().Config
	if got := public.WithStatus(installBoot, contractCap).Image.URL; got != public.Image.URL {
		t.Fatalf("a public image was rewritten to %s", got)
	}
	if capability, file, ok := ParseWindowPath(WindowPath(contractCap, WindowOSImage)); !ok || capability != contractCap || file != WindowOSImage {
		t.Fatal("the image path does not parse")
	}
}

func TestGCSImagesReadsOnlyItsBuckets(t *testing.T) {
	var asked atomic.Int32
	var seen http.Header
	var path string
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		seen, path = r.Header.Clone(), r.URL.Path
		w.WriteHeader(http.StatusPartialContent)
		io.WriteString(w, "bytes")
	}))
	t.Cleanup(storage.Close)
	images := &GCSImages{Buckets: []string{privateBucket}, BaseURL: storage.URL, Client: storage.Client(), Token: func(context.Context) (string, error) { return "tok", nil }}
	if images.Holds(ImageStoreScheme+"other-bucket/a") || !images.Holds(privateImage) {
		t.Fatal("Holds")
	}
	if _, err := images.Get(t.Context(), ImageStoreScheme+"other-bucket/a", http.Header{}); err == nil || asked.Load() != 0 {
		t.Fatal("another bucket was read")
	}
	response, err := images.Get(t.Context(), privateImage, http.Header{"Range": {"bytes=5-"}, "If-Range": {`"e"`}, "Cookie": {"x"}})
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if path != "/"+privateBucket+"/talos/metal-amd64.raw" || seen.Get("Authorization") != "Bearer tok" || seen.Get("Range") != "bytes=5-" || seen.Get("If-Range") != `"e"` || seen.Get("Cookie") != "" {
		t.Fatalf("asked %s with %v", path, seen)
	}
	images.Token = func(context.Context) (string, error) { return "", errors.New("no token") }
	if _, err := images.Get(t.Context(), privateImage, http.Header{}); err == nil || asked.Load() != 1 {
		t.Fatal("read without a token")
	}
}

func TestMetadataTokenIsCachedUntilItNearlyExpires(t *testing.T) {
	var asked atomic.Int32
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "flavor", http.StatusForbidden)
			return
		}
		n := asked.Add(1)
		io.WriteString(w, `{"access_token":"token-`+string(rune('0'+n))+`","expires_in":3599,"token_type":"Bearer"}`)
	}))
	t.Cleanup(metadata.Close)
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	source := &MetadataToken{URL: metadata.URL, Client: metadata.Client(), Now: func() time.Time { return now }}
	for range 3 {
		if token, err := source.Token(t.Context()); err != nil || token != "token-1" {
			t.Fatalf("%q %v", token, err)
		}
	}
	now = now.Add(59 * time.Minute)
	if token, err := source.Token(t.Context()); err != nil || token != "token-2" || asked.Load() != 2 {
		t.Fatalf("%q %v after %d", token, err, asked.Load())
	}
}

type droppingStore struct{ WindowStore }

func (d droppingStore) Create(ctx context.Context, w Window, secrets WindowSecrets, admission Admission) (Window, error) {
	w.OSImage = ""
	return d.WindowStore.Create(ctx, w, secrets, admission)
}

func TestAnOpenWhoseStoreDropsTheOSImageIsRefused(t *testing.T) {
	images := &fakeImages{buckets: []string{privateBucket}, image: privateBytes}
	f := newInstallFixture(t, func(o *InstallOptions) {
		o.Images = images
		o.Store = droppingStore{NewMemoryWindowStore()}
	})
	request := f.defaultRequest()
	request.Config.Image.URL = privateImage
	for range 2 {
		if got := f.open(request); got.code != http.StatusInternalServerError || !strings.Contains(got.body, OSImageDroppedMessage) {
			t.Fatalf("open: %d %s", got.code, got.body)
		}
		if windows := f.windows(); len(windows) != 0 {
			t.Fatalf("the refused open left %d windows", len(windows))
		}
	}
	if !strings.Contains(f.events.String(), "window-os-image-dropped") {
		t.Fatalf("events %s", f.events.String())
	}
	public := f.defaultRequest()
	if got := f.open(public); got.code != http.StatusOK {
		t.Fatalf("a public image on the same store: %d %s", got.code, got.body)
	}
}

func TestAWindowStreamsItsImageOnceAtATime(t *testing.T) {
	f, images, request := newPrivateFixture(t)
	f.pin(request, installSource)
	capability := f.capability(installSource, installMACs[0])
	takeConfig(t, f, capability)
	images.mu.Lock()
	images.hold = make(chan struct{})
	images.mu.Unlock()
	first := make(chan *httptest.ResponseRecorder)
	go func() { first <- getImage(f, capability, installSource, nil) }()
	for images.count() == 0 {
		time.Sleep(time.Millisecond)
	}
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- getImage(f, capability, installSource, nil) }()
	var second *httptest.ResponseRecorder
	select {
	case second = <-answered:
	case <-time.After(10 * time.Second):
		close(images.hold)
		t.Fatal("a second stream was started while the first ran")
	}
	if second.Code != http.StatusServiceUnavailable || second.Header().Get("Connection") != "close" || images.count() != 1 {
		t.Fatalf("a second stream while the first runs: %d, the store read %d times", second.Code, images.count())
	}
	close(images.hold)
	if got := <-first; got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), privateBytes) {
		t.Fatalf("the first stream: %d, %d bytes", got.Code, got.Body.Len())
	}
	if got := getImage(f, capability, installSource, map[string]string{"Range": "bytes=10-"}); got.Code != http.StatusPartialContent {
		t.Fatalf("a resume after the first stream ended: %d", got.Code)
	}
}
