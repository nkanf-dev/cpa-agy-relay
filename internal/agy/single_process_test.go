package agy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type trackingWriteCloser struct {
	closed atomic.Bool
}

func (n *trackingWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (n *trackingWriteCloser) Close() error {
	n.closed.Store(true)
	return nil
}

func newFakeACPClient(key string, autoReap bool) (*acpClient, *trackingWriteCloser) {
	in := &trackingWriteCloser{}
	c := &acpClient{
		key:      key,
		in:       in,
		dead:     make(chan struct{}),
		reaped:   make(chan struct{}),
		pending:  map[int64]chan acpReply{},
		sessions: map[string]*acpSink{},
		seeding:  map[string]bool{},
		stderr:   &tailBuffer{max: 128},
	}
	if autoReap {
		go func() {
			<-c.dead
			close(c.reaped)
		}()
	}
	return c, in
}

var _ io.WriteCloser = (*trackingWriteCloser)(nil)

func TestParseSingleProcessConfig(t *testing.T) {
	if DefaultConfig().SingleProcess {
		t.Fatal("default SingleProcess should be false")
	}
	cfg, err := ParseConfig([]byte("single_process: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SingleProcess {
		t.Fatal("expected SingleProcess=true")
	}
	if !acpSettingsChanged(DefaultConfig(), cfg) {
		t.Fatal("expected acpSettingsChanged to detect SingleProcess toggle")
	}
	if _, err := ParseConfig([]byte("single_process: maybe\n")); err == nil {
		t.Fatal("expected invalid single_process value to fail")
	}
}

func TestAcquireAGYSlotSerializesAndRespectsLimits(t *testing.T) {
	cfg := Config{SingleProcess: true}

	// Verify mutual exclusion.
	var active, maxActive atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := acquireAGYSlot(context.Background(), cfg, time.Second)
			if err != nil {
				t.Errorf("acquireAGYSlot: %v", err)
				return
			}
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			active.Add(-1)
			release()
			release() // idempotent
		}()
	}
	wg.Wait()
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("max concurrent slot holders = %d, want 1", got)
	}

	// Verify maxWait returns retryable 503 agy_busy.
	hold, err := acquireAGYSlot(context.Background(), cfg, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer hold()

	_, err = acquireAGYSlot(context.Background(), cfg, 40*time.Millisecond)
	ae := AsError(err)
	if ae.Code != "agy_busy" || ae.HTTPStatus != http.StatusServiceUnavailable || !ae.Retryable {
		t.Fatalf("unexpected busy error: %#v (raw=%v)", ae, err)
	}

	// Verify canceled context returns immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireAGYSlot(ctx, cfg, time.Second); err == nil || AsError(err).Message != context.Canceled.Error() {
		t.Fatalf("expected context canceled error, got %v", err)
	}

	// Verify disabled mode does not block.
	noop, err := acquireAGYSlot(context.Background(), Config{SingleProcess: false}, time.Millisecond)
	if err != nil {
		t.Fatalf("disabled mode should not block: %v", err)
	}
	noop()
}

func TestEvictResidentsAndWaitKeepsTargetAndWaitsForReap(t *testing.T) {
	resetACPQuiesceForTest()
	keepClient, keepIn := newFakeACPClient("keep", true)
	otherClient, otherIn := newFakeACPClient("other", false)
	reapStarted := make(chan struct{})
	go func() {
		<-otherClient.dead
		close(reapStarted)
		time.Sleep(40 * time.Millisecond)
		close(otherClient.reaped)
	}()

	acpPool.Lock()
	acpPool.clients["keep"] = keepClient
	acpPool.clients["other"] = otherClient
	acpPool.Unlock()
	t.Cleanup(func() {
		keepClient.shutdownAndWait(errors.New("cleanup"), time.Second)
		acpPool.Lock()
		acpPool.clients = map[string]*acpClient{}
		acpPool.temps = map[*acpClient]struct{}{}
		acpPool.retiring = map[*acpClient]struct{}{}
		acpPool.Unlock()
	})

	evictResidentsAndWait("keep", errors.New("evict test"))

	if keepIn.closed.Load() || !keepClient.alive() {
		t.Fatal("expected keepClient to stay alive")
	}
	if !otherIn.closed.Load() || otherClient.alive() {
		t.Fatal("expected otherClient to be shut down")
	}
	select {
	case <-reapStarted:
	default:
		t.Fatal("expected otherClient reap goroutine to start")
	}
	select {
	case <-otherClient.reaped:
	default:
		t.Fatal("evictResidentsAndWait returned before otherClient was reaped")
	}
}

func TestEvictResidentsAndWaitWaitsForRetiring(t *testing.T) {
	resetACPQuiesceForTest()
	retiringClient, in := newFakeACPClient("retiring", false)
	go func() {
		<-retiringClient.dead
		time.Sleep(30 * time.Millisecond)
		close(retiringClient.reaped)
	}()
	acpPool.Lock()
	acpPool.retiring[retiringClient] = struct{}{}
	acpPool.Unlock()
	t.Cleanup(func() {
		acpPool.Lock()
		acpPool.clients = map[string]*acpClient{}
		acpPool.temps = map[*acpClient]struct{}{}
		acpPool.retiring = map[*acpClient]struct{}{}
		acpPool.Unlock()
	})

	evictResidentsAndWait("", errors.New("switch mode"))
	if !in.closed.Load() {
		t.Fatal("expected retiringClient stdin closed")
	}
	select {
	case <-retiringClient.reaped:
	default:
		t.Fatal("evictResidentsAndWait returned before retiringClient was reaped")
	}
}

func TestDetachColdACP(t *testing.T) {
	resetACPQuiesceForTest()
	cold, _ := newFakeACPClient("cold", true)
	warm, _ := newFakeACPClient("warm", true)
	warm.models.Fetched = time.Now()
	acpPool.Lock()
	acpPool.clients["cold"] = cold
	acpPool.clients["warm"] = warm
	acpPool.Unlock()
	t.Cleanup(func() {
		cold.shutdownAndWait(errors.New("cleanup"), time.Second)
		warm.shutdownAndWait(errors.New("cleanup"), time.Second)
		acpPool.Lock()
		acpPool.clients = map[string]*acpClient{}
		acpPool.Unlock()
	})

	if got := detachColdACP(warm); got != nil {
		t.Fatal("expected warm resident not to be detached")
	}
	if got := detachColdACP(cold); got != cold {
		t.Fatalf("expected cold resident detached, got %v", got)
	}
	acpPool.Lock()
	_, stillThere := acpPool.clients["cold"]
	acpPool.Unlock()
	if stillThere {
		t.Fatal("expected cold resident removed from pool")
	}
}
