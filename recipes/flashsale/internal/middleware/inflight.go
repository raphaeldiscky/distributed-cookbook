// Package middleware holds the flashsale recipe's own Echo middleware.
//
// It lives here rather than in pkg/ because there is one consumer today, and
// because docs/ROADMAP.md reserves dedicated `ratelimiting` and `load-shedding`
// recipes — the general-purpose versions belong there, taught properly, not
// extracted from here by accident.
package middleware

import (
	"net/http"
	"strconv"

	"github.com/labstack/echo/v4"

	"github.com/raphaeldiscky/distributed-cookbook/recipes/flashsale/internal/dto"
	"github.com/raphaeldiscky/distributed-cookbook/recipes/flashsale/internal/metrics"
)

// retryAfterSeconds is what a shed buyer is told to wait. One second is a
// deliberate placeholder: a real deployment derives it from the queue's drain
// rate, and this recipe has no queue to measure.
const retryAfterSeconds = 1

// InFlight bounds the number of checkouts executing at once, refusing the rest
// immediately with 429.
//
// Bounded CONCURRENCY, not a rate limit, and the distinction is the whole point.
// Every adapter that records a sale does one INSERT through a pool of
// Shared.PostgresMaxConns connections, so concurrency is the dimension that
// actually saturates. A request-per-second limit cannot tell that responses got
// slower, and so cannot protect a resource whose service time is what moved.
//
// Set limit == pool size and no request ever waits on pool.Acquire: the queue
// does not disappear, it MOVES from inside pgx — where it is invisible,
// unbounded and unsheddable — to the edge, where it is none of those things.
// That relocation is what this middleware is for.
//
// limit <= 0 disables it entirely and returns a pass-through, which is the
// default so that every figure published before this existed stays reproducible.
//
// ponytail: fixed capacity with immediate rejection. If a hard cap proves too
// blunt, the upgrades in order are a bounded queue with a wait timeout, then
// adaptive concurrency (AIMD on observed latency, à la Netflix
// concurrency-limits). Both need a tuning story this recipe has not earned yet.
func InFlight(limit int, m *metrics.Metrics, defaultKind string) echo.MiddlewareFunc {
	if limit <= 0 {
		return func(next echo.HandlerFunc) echo.HandlerFunc { return next }
	}

	// A buffered channel IS the semaphore. golang.org/x/sync/semaphore would do
	// the same job, but it is only an indirect dependency here and promoting it
	// in go.mod to replace five lines of channel is a poor trade.
	tokens := make(chan struct{}, limit)
	retryAfter := strconv.Itoa(retryAfterSeconds)

	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			select {
			case tokens <- struct{}{}:
				defer func() { <-tokens }()

				return next(c)
			default:
				// The non-blocking default is the load shedding. Blocking here
				// would rebuild the very queue the middleware exists to remove.
				kind := c.Param("adapter")
				if kind == "" {
					kind = defaultKind
				}

				m.CheckoutAttempts.WithLabelValues(kind, string(metrics.OutcomeShed)).Inc()

				c.Response().Header().Set("Retry-After", retryAfter)

				return c.JSON(http.StatusTooManyRequests, dto.ErrResp{Error: "shed"})
			}
		}
	}
}
