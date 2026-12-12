package apistore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	toolscache "k8s.io/client-go/tools/cache"
)

const (
	defaultLoadTimeout    = 10 * time.Second
	defaultMaxLoadTimeout = 2 * time.Minute
)

var (
	errLoadSlow  = errors.New("the API server did not send every object in time")
	errLoadEnded = errors.New("the API server ended the answer before it had sent every object")
)

type loads struct {
	kind           string
	source         toolscache.ListerWatcherWithContext
	first, longest time.Duration
	log            logr.Logger

	mu     sync.Mutex
	slow   int
	failed int
	since  time.Time
}

func boundedInformer(first, longest time.Duration, log logr.Logger) func(toolscache.ListerWatcher, runtime.Object, time.Duration, toolscache.Indexers) toolscache.SharedIndexInformer {
	return func(source toolscache.ListerWatcher, object runtime.Object, resync time.Duration, indexers toolscache.Indexers) toolscache.SharedIndexInformer {
		l := &loads{kind: fmt.Sprintf("%T", object), source: toolscache.ToListerWatcherWithContext(source), first: first, longest: longest, log: log}
		return toolscache.NewSharedIndexInformer(&toolscache.ListWatch{ListWithContextFunc: l.list, WatchFuncWithContext: l.watch}, object, resync, indexers)
	}
}

func (l *loads) begin() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.since.IsZero() {
		l.since = time.Now()
	}
	return min(l.first<<min(l.slow, 10), l.longest)
}

func (l *loads) failure(err error, limit time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failed++
	if errors.Is(err, errLoadSlow) {
		l.slow++
	}
	l.log.Error(err, "the windows could not be loaded from the API server and are asked for again", "kind", l.kind, "attempt", l.failed, "limit", limit.String(), "loadingFor", time.Since(l.since).Round(time.Millisecond).String())
}

func (l *loads) loaded() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failed > 0 {
		l.log.Info("loaded from the API server after failed attempts", "kind", l.kind, "failedAttempts", l.failed, "loadingFor", time.Since(l.since).Round(time.Millisecond).String())
	}
	l.slow, l.failed, l.since = 0, 0, time.Time{}
}

func (l *loads) list(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
	limit := l.begin()
	bounded, cancel := context.WithTimeoutCause(ctx, limit, errLoadSlow)
	defer cancel()
	list, err := l.source.ListWithContext(bounded, options)
	if err != nil {
		if ctx.Err() == nil {
			if errors.Is(context.Cause(bounded), errLoadSlow) {
				err = fmt.Errorf("%w: %w", errLoadSlow, err)
			}
			l.failure(err, limit)
		}
		return nil, err
	}
	if page, err := meta.ListAccessor(list); err != nil || page.GetContinue() == "" {
		l.loaded()
	}
	return list, nil
}

func (l *loads) watch(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
	if options.SendInitialEvents == nil || !*options.SendInitialEvents {
		return l.source.WatchWithContext(ctx, options)
	}
	limit := l.begin()
	bounded, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(limit, func() { cancel(errLoadSlow) })
	source, err := l.source.WatchWithContext(bounded, options)
	if err != nil {
		timer.Stop()
		slow := errors.Is(context.Cause(bounded), errLoadSlow)
		cancel(nil)
		if ctx.Err() == nil {
			if slow {
				err = fmt.Errorf("%w: %w", errLoadSlow, err)
			}
			l.failure(err, limit)
		}
		return nil, err
	}
	w := &loadingWatch{results: make(chan watch.Event), stopped: make(chan struct{})}
	go func() {
		defer close(w.results)
		defer cancel(nil)
		defer source.Stop()
		defer timer.Stop()
		if err := l.follow(bounded, w, source, timer); err != nil && ctx.Err() == nil {
			l.failure(err, limit)
			status := apierrors.NewTimeoutError(err.Error(), 0).Status()
			w.send(watch.Event{Type: watch.Error, Object: &status})
		}
	}()
	return w, nil
}

func (l *loads) follow(ctx context.Context, w *loadingWatch, source watch.Interface, timer *time.Timer) error {
	loading := true
	for {
		select {
		case <-w.stopped:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		case event, ok := <-source.ResultChan():
			if loading && errors.Is(context.Cause(ctx), errLoadSlow) {
				return errLoadSlow
			}
			switch {
			case !ok && loading:
				return errLoadEnded
			case !ok:
				return nil
			case loading && event.Type == watch.Error:
				return fmt.Errorf("the API server refused the load: %w", apierrors.FromObject(event.Object))
			case loading && lastOfLoad(event):
				if !timer.Stop() {
					return errLoadSlow
				}
				loading = false
				l.loaded()
			}
			if !w.send(event) {
				return nil
			}
		}
	}
}

func lastOfLoad(event watch.Event) bool {
	if event.Type != watch.Bookmark {
		return false
	}
	object, err := meta.Accessor(event.Object)
	return err == nil && object.GetAnnotations()[metav1.InitialEventsAnnotationKey] == "true"
}

type loadingWatch struct {
	results chan watch.Event
	stopped chan struct{}
	once    sync.Once
}

func (w *loadingWatch) Stop() { w.once.Do(func() { close(w.stopped) }) }

func (w *loadingWatch) ResultChan() <-chan watch.Event { return w.results }

func (w *loadingWatch) send(event watch.Event) bool {
	select {
	case w.results <- event:
		return true
	case <-w.stopped:
		return false
	}
}
