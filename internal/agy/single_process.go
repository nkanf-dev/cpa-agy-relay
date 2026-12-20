package agy

import (
	"context"
	"net/http"
	"sync"
	"time"
)

const (
	singleProcessTurnWait     = 60 * time.Second
	singleProcessLimitsWait   = 10 * time.Second
	singleProcessDiscoverWait = 5 * time.Second
	singleProcessReapTimeout  = 5 * time.Second
)

// agyProcessSlot serializes agy OS subprocesses when Config.SingleProcess is enabled.
var agyProcessSlot = make(chan struct{}, 1)

func agyBusyError() error {
	return &Error{
		Code:              "agy_busy",
		Message:           "another Antigravity CLI process is active in single_process mode; please retry",
		HTTPStatus:        http.StatusServiceUnavailable,
		Retryable:         true,
		RetryAfterSeconds: 5,
	}
}

// acquireAGYSlot serializes agy execution when cfg.SingleProcess is enabled.
// maxWait caps waiting so a parked MCP turn cannot block unrelated requests indefinitely.
// Callers must never hold the slot across MCP tool-result resume calls or acquire it nestedly.
func acquireAGYSlot(ctx context.Context, cfg Config, maxWait time.Duration) (func(), error) {
	if !cfg.SingleProcess {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx := ctx
	if maxWait > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, maxWait)
		defer cancel()
	}
	select {
	case agyProcessSlot <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-agyProcessSlot
			})
		}, nil
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return nil, classifyAgyError(ctx.Err(), "")
		}
		return nil, agyBusyError()
	}
}

func (c *acpClient) shutdownAndWait(reason error, timeout time.Duration) {
	if c == nil {
		return
	}
	if c.reaped != nil {
		select {
		case <-c.reaped:
			return
		default:
		}
	}
	c.shutdown(reason)
	if c.reaped == nil {
		return
	}
	if timeout <= 0 {
		timeout = singleProcessReapTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.reaped:
	case <-timer.C:
	}
}

func shutdownACPForConfig(cfg Config, c *acpClient, reason error) {
	if c == nil {
		return
	}
	if cfg.SingleProcess {
		c.shutdownAndWait(reason, singleProcessReapTimeout)
		return
	}
	c.shutdown(reason)
}
