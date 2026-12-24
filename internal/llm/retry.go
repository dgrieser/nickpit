package llm

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/mittwald/cli-kit/ai"
	"github.com/mittwald/cli-kit/ai/retryafter"
)

type Retrier struct {
	MaxRetries     int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	// MaxTotalRateLimitWait caps the cumulative time a single request is
	// allowed to spend waiting on rate-limit (429) retries. Once the total
	// would exceed this budget the caller stops retrying and surfaces the
	// last rate-limit error. Zero disables the wait cap, in which case 429
	// retries fall back to the MaxRetries count bound: without either, a
	// permanently rate-limited endpoint would stall a lane forever.
	MaxTotalRateLimitWait time.Duration
	maxRateLimitDelay     atomic.Int64
	RetryableHTTP         map[int]struct{}
	now                   func() time.Time
	// rand returns a value in [0, 1) used to jitter computed backoffs so
	// concurrent lanes do not retry in lockstep. nil uses math/rand; tests
	// stub it for determinism.
	rand func() float64
}

func NewRetrier() *Retrier {
	r := &Retrier{
		MaxRetries:            5,
		InitialBackoff:        time.Second,
		MaxBackoff:            30 * time.Second,
		MaxTotalRateLimitWait: 10 * time.Minute,
		RetryableHTTP: map[int]struct{}{
			http.StatusTooManyRequests:     {},
			http.StatusInternalServerError: {},
			http.StatusBadGateway:          {},
			http.StatusServiceUnavailable:  {},
			http.StatusGatewayTimeout:      {},
		},
	}
	r.maxRateLimitDelay.Store(int64(5 * time.Minute))
	return r
}

func (r *Retrier) SetMaxRateLimitDelay(delay time.Duration) {
	r.maxRateLimitDelay.Store(int64(delay))
}

func (r *Retrier) MaxRateLimitDelay() time.Duration {
	return time.Duration(r.maxRateLimitDelay.Load())
}

func (r *Retrier) ShouldRetry(status int) bool {
	_, ok := r.RetryableHTTP[status]
	return ok
}

func (r *Retrier) BackoffForHTTPStatus(attempt, status int, resp *http.Response, message string) time.Duration {
	if status == http.StatusTooManyRequests {
		if delay, ok := r.RateLimitMessageDelay(message); ok {
			return delay
		}
	}
	return r.Backoff(attempt, resp)
}

func (r *Retrier) Backoff(attempt int, resp *http.Response) time.Duration {
	ceiling := r.MaxRateLimitDelay()
	if ceiling <= 0 {
		ceiling = r.MaxBackoff
	}
	rt := ai.Retrier{InitialBackoff: r.InitialBackoff, MaxBackoff: r.MaxBackoff, MaxRetryAfter: ceiling, Now: r.now, Random: r.rand}
	return rt.Backoff(attempt, resp)
}

func (r *Retrier) RateLimitMessageDelay(message string) (time.Duration, bool) {
	now := time.Now
	if r.now != nil {
		now = r.now
	}
	return retryafter.Text(message, now(), r.MaxRateLimitDelay())
}

func (r *Retrier) WaitFor(ctx context.Context, d time.Duration) error { return ai.Wait(ctx, d) }
