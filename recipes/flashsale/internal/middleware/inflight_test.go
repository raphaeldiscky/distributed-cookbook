package middleware_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/raphaeldiscky/distributed-cookbook/recipes/flashsale/internal/metrics"
	"github.com/raphaeldiscky/distributed-cookbook/recipes/flashsale/internal/middleware"
)

const testKind = "pg_cond"

// newCtx builds an Echo context for POST /checkout/pg_cond with the :adapter
// path param already bound, which is what route-level middleware sees.
func newCtx(e *echo.Echo) (echo.Context, *httptest.ResponseRecorder) {
	req := httptest.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		"/checkout/"+testKind,
		http.NoBody,
	)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("adapter")
	c.SetParamValues(testKind)

	return c, rec
}

func shedCount(t *testing.T, reg *prometheus.Registry) float64 {
	t.Helper()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	for _, f := range families {
		if f.GetName() != "cookbook_flashsale_checkout_attempts_total" {
			continue
		}

		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "outcome" && l.GetValue() == string(metrics.OutcomeShed) {
					return m.GetCounter().GetValue()
				}
			}
		}
	}

	return 0
}

// TestInFlightAdmitsUpToLimit pins the load-bearing behavior: the first `limit`
// concurrent requests run, the next is refused with 429 rather than queued, and
// releasing a token makes room again.
func TestInFlightAdmitsUpToLimit(t *testing.T) {
	t.Parallel()

	const limit = 2

	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	e := echo.New()

	// Handlers park here so the tokens stay held while we probe the limit.
	release := make(chan struct{})
	entered := make(chan struct{}, limit)
	parkErrs := make(chan error, limit)

	var parked sync.WaitGroup

	mw := middleware.InFlight(limit, m, testKind)
	handler := mw(func(_ echo.Context) error {
		entered <- struct{}{}

		<-release

		return nil
	})

	for range limit {
		c, _ := newCtx(e)

		parked.Add(1)

		go func() {
			defer parked.Done()

			parkErrs <- handler(c)
		}()
	}

	// Both tokens are held only once both handlers are actually inside.
	for range limit {
		<-entered
	}

	// The third request must be shed, not blocked.
	c, rec := newCtx(e)
	if err := handler(c); err != nil {
		t.Fatalf("shed path returned an error: %v", err)
	}

	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("over-limit request: got status %d, want %d", rec.Code, http.StatusTooManyRequests)
	}

	if got := rec.Header().Get("Retry-After"); got == "" {
		t.Error("over-limit request: Retry-After header missing")
	}

	if got := shedCount(t, reg); got != 1 {
		t.Errorf("shed counter for %q: got %v, want 1", testKind, got)
	}

	// Releasing the tokens must free the slots again — a middleware that leaked
	// them would shed forever after the first burst, which is the failure mode
	// worth a test.
	close(release)
	parked.Wait()
	close(parkErrs)

	for err := range parkErrs {
		if err != nil {
			t.Fatalf("admitted handler returned an error: %v", err)
		}
	}

	c, rec = newCtx(e)
	if err := handler(c); err != nil {
		t.Fatalf("post-release request: %v", err)
	}

	<-entered

	if rec.Code == http.StatusTooManyRequests {
		t.Error("post-release request was shed; tokens were not returned")
	}
}

// TestInFlightDisabledIsPassThrough guards the default: limit 0 must not shed,
// so every figure published before this middleware existed stays reproducible.
func TestInFlightDisabledIsPassThrough(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	e := echo.New()

	mw := middleware.InFlight(0, m, testKind)
	handler := mw(func(c echo.Context) error {
		return c.NoContent(http.StatusOK)
	})

	// More calls than any plausible limit; none may be refused.
	for i := range 100 {
		c, rec := newCtx(e)
		if err := handler(c); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}

		if rec.Code != http.StatusOK {
			t.Fatalf("call %d: got status %d, want %d", i, rec.Code, http.StatusOK)
		}
	}

	if got := shedCount(t, reg); got != 0 {
		t.Errorf("shed counter with limit 0: got %v, want 0", got)
	}
}
