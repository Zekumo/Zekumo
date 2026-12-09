package funcs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"zekumo/internal/repo"
)

func TestAdmissionCancellationDoesNotConsumeASlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGuard(1 << 30)
		for i := 0; i < maxConcurrent; i++ {
			if err := g.acquire(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- g.acquire(ctx) }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("acquire: %v", err)
		}
		if len(g.sem) != maxConcurrent {
			t.Fatalf("slots=%d", len(g.sem))
		}
		for i := 0; i < maxConcurrent; i++ {
			g.release()
		}
		if err := g.acquire(ctx); !errors.Is(err, context.Canceled) || len(g.sem) != 0 {
			t.Fatalf("pre-cancel %v slots=%d", err, len(g.sem))
		}
	})
}

func TestCancelledInvocationStopsBeforeNextScriptStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := new(Runtime)
		ctx, cancel := context.WithCancel(t.Context())
		entered, resume := make(chan struct{}), make(chan struct{})
		next := false
		req := Request{Body: map[string]func(){"enter": func() { close(entered); <-resume }, "next": func() { next = true }}}
		done := make(chan error, 1)
		go func() {
			_, err := rt.Execute(ctx, "fixture", &repo.CloudFunction{GameID: "fixture", Name: "lifecycle", Code: "request.body.enter(); request.body.next(); 42"}, req)
			done <- err
		}()
		<-entered
		cancel()
		synctest.Wait()
		close(resume)
		if err := <-done; !errors.Is(err, context.Canceled) || next {
			t.Fatalf("error=%v ran next=%v", err, next)
		}
		rt.guard.mu.Lock()
		active := len(rt.guard.active)
		rt.guard.mu.Unlock()
		if active != 0 || len(rt.guard.sem) != 0 {
			t.Fatalf("live VM=%d slots=%d", active, len(rt.guard.sem))
		}
		result, err := rt.Execute(t.Context(), "fixture", &repo.CloudFunction{GameID: "fixture", Name: "next", Code: "21+21"}, Request{})
		if err != nil || result.Result != int64(42) {
			t.Fatalf("next invocation %+v: %v", result, err)
		}
	})
}

func TestRunningFetchInheritsCallerCancellation(t *testing.T) {
	entered := make(chan struct{})
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(entered); <-r.Context().Done() }))
	defer endpoint.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	u, _ := url.Parse(endpoint.URL)
	rt := Runtime{AllowPrivateHTTP: true}
	done := make(chan error, 1)
	go func() { _, err := rt.doFetch(ctx, u.Hostname(), u.String(), fetchOptions{}); done <- err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("local fixture not reached")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("fetch: %v", err)
	}
}

func TestFunctionInvocationBindsPersistedGame(t *testing.T) {
	rt := new(Runtime)
	for _, fn := range []*repo.CloudFunction{nil, {GameID: "another-game", Name: "fixture", Code: "21+21"}} {
		if _, err := rt.Execute(t.Context(), "fixture", fn, Request{}); !errors.Is(err, errInvocationScope) {
			t.Fatalf("wrong scope accepted: %v", err)
		}
	}
	if rt.guard != nil {
		t.Fatal("invalid invocation created runtime resources")
	}
}
