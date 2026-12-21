package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/formbricks/hub/internal/huberrors"
)

type batcherTestClient struct {
	mu           sync.Mutex
	batches      [][]string
	batchErr     error
	batchVectors [][]float32
	batchBlock   <-chan struct{}
	queryCalls   int
	singleCalls  int
	singleErrs   map[string]error
	singleBlock  <-chan struct{}
	singleStart  chan<- string
}

// CreateEmbedding records individual retries and models per-input provider outcomes.
func (c *batcherTestClient) CreateEmbedding(ctx context.Context, input string) ([]float32, error) {
	c.mu.Lock()
	c.singleCalls++
	err := c.singleErrs[input]
	c.mu.Unlock()

	if c.singleStart != nil {
		c.singleStart <- input
	}

	if c.singleBlock != nil {
		select {
		case <-c.singleBlock:
		case <-ctx.Done():
			return nil, fmt.Errorf("test single provider: %w", ctx.Err())
		}
	}

	if err != nil {
		return nil, err
	}

	return []float32{float32(len(input))}, nil
}

func (c *batcherTestClient) CreateEmbeddingForQuery(_ context.Context, input string) ([]float32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.queryCalls++

	return []float32{float32(len(input))}, nil
}

// CreateEmbeddings records coalesced calls and can return a shared failure or malformed vectors.
func (c *batcherTestClient) CreateEmbeddings(ctx context.Context, inputs []string) ([][]float32, error) {
	if c.batchBlock != nil {
		select {
		case <-c.batchBlock:
		case <-ctx.Done():
			return nil, fmt.Errorf("test batch provider: %w", ctx.Err())
		}
	}

	c.mu.Lock()
	c.batches = append(c.batches, append([]string(nil), inputs...))
	err := c.batchErr
	vectors := c.batchVectors
	c.mu.Unlock()

	if err != nil {
		return nil, err
	}

	if vectors != nil {
		return vectors, nil
	}

	vectors = make([][]float32, len(inputs))
	for i, input := range inputs {
		vectors[i] = []float32{float32(len(input))}
	}

	return vectors, nil
}

func TestBatchingEmbeddingClientGroupsAndMapsResults(t *testing.T) {
	provider := &batcherTestClient{}

	batcher, ok := NewBatchingEmbeddingClient(provider, EmbeddingBatchConfig{
		BatchSize: 3, MaxWait: time.Second, MaxInFlight: 1,
	}, nil)
	if !ok {
		t.Fatal("batch client was not enabled")
	}

	inputs := []string{"a", "bb", "ccc"}
	results := make([][]float32, len(inputs))
	errs := make([]error, len(inputs))

	var waitGroup sync.WaitGroup
	for i := range inputs {
		waitGroup.Go(func() {
			results[i], errs[i] = batcher.CreateEmbedding(context.Background(), inputs[i])
		})
	}

	waitGroup.Wait()

	for i := range inputs {
		if errs[i] != nil {
			t.Fatalf("input %d error = %v", i, errs[i])
		}

		if !reflect.DeepEqual(results[i], []float32{float32(len(inputs[i]))}) {
			t.Fatalf("input %d result = %v", i, results[i])
		}
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()

	if len(provider.batches) != 1 || len(provider.batches[0]) != 3 {
		t.Fatalf("batches = %v, want one batch of 3", provider.batches)
	}
}

func TestBatchingEmbeddingClientPartialBatchAndQueryBypass(t *testing.T) {
	provider := &batcherTestClient{}
	batcher, _ := NewBatchingEmbeddingClient(provider, EmbeddingBatchConfig{
		BatchSize: 8, MaxWait: 5 * time.Millisecond, MaxInFlight: 1,
	}, nil)

	vector, err := batcher.CreateEmbedding(context.Background(), "document")
	if err != nil || !reflect.DeepEqual(vector, []float32{8}) {
		t.Fatalf("document result = %v, %v", vector, err)
	}

	if _, err := batcher.CreateEmbeddingForQuery(context.Background(), "query"); err != nil {
		t.Fatalf("query error = %v", err)
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()

	if len(provider.batches) != 1 || provider.queryCalls != 1 || provider.singleCalls != 0 {
		t.Fatalf("batches=%v query=%d single=%d", provider.batches, provider.queryCalls, provider.singleCalls)
	}
}

// TestBatchingEmbeddingClientInputSpecificErrorRetriesRequestsIndividually verifies that valid
// peers survive an input-specific batch rejection and singles run concurrently.
func TestBatchingEmbeddingClientInputSpecificErrorRetriesRequestsIndividually(t *testing.T) {
	batchErr := fmt.Errorf("batch rejected: %w", huberrors.NewTerminalProviderError(
		huberrors.TerminalReasonLength, errors.New("input too long")))
	badInputErr := huberrors.NewTerminalProviderError(huberrors.TerminalReasonLength, errors.New("input rejected"))
	singleBlock := make(chan struct{})
	singleStart := make(chan string, 3)
	provider := &batcherTestClient{
		batchErr:    batchErr,
		singleErrs:  map[string]error{"bad": badInputErr},
		singleBlock: singleBlock,
		singleStart: singleStart,
	}
	batcher, _ := NewBatchingEmbeddingClient(provider, EmbeddingBatchConfig{
		BatchSize: 3, MaxWait: time.Second, MaxInFlight: 1,
	}, nil)

	inputs := []string{"first", "bad", "third"}
	results := make([][]float32, len(inputs))
	errs := make([]error, len(inputs))

	var waitGroup sync.WaitGroup
	for i := range inputs {
		waitGroup.Go(func() {
			results[i], errs[i] = batcher.CreateEmbedding(context.Background(), inputs[i])
		})
	}

	deadline := time.After(time.Second)

	for range inputs {
		select {
		case <-singleStart:
		case <-deadline:
			close(singleBlock)
			waitGroup.Wait()
			t.Fatal("individual retries did not start concurrently")
		}
	}

	close(singleBlock)

	waitGroup.Wait()

	for i := range inputs {
		if inputs[i] == "bad" {
			if !errors.Is(errs[i], badInputErr) {
				t.Fatalf("bad input error = %v, want input rejection", errs[i])
			}

			continue
		}

		if errs[i] != nil || !reflect.DeepEqual(results[i], []float32{float32(len(inputs[i]))}) {
			t.Fatalf("input %q result = %v, %v", inputs[i], results[i], errs[i])
		}
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()

	if len(provider.batches) != 1 {
		t.Fatalf("batch calls = %d, want 1 before the individual retries", len(provider.batches))
	}

	if provider.singleCalls != len(inputs) {
		t.Fatalf("single calls = %d, want %d", provider.singleCalls, len(inputs))
	}
}

// TestBatchingEmbeddingClientSplitsAtBatchSize pins how many provider calls N documents cost: one per
// full batch as soon as it fills, plus one for the remainder when the wait timer fires (ENG-3802).
// synctest's fake clock makes the timer deterministic, so the remainder is asserted absent before
// MaxWait and present after it.
func TestBatchingEmbeddingClientSplitsAtBatchSize(t *testing.T) {
	const (
		batchSize = 4
		maxWait   = 50 * time.Millisecond
	)

	tests := []struct {
		name   string
		inputs int
		want   []int
	}{
		{name: "one full batch", inputs: batchSize, want: []int{batchSize}},
		{name: "one over a batch", inputs: batchSize + 1, want: []int{batchSize, 1}},
		{name: "two full batches", inputs: 2 * batchSize, want: []int{batchSize, batchSize}},
		{name: "two full batches and a timed remainder", inputs: 2*batchSize + 1, want: []int{batchSize, batchSize, 1}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider := &batcherTestClient{}

				batcher, ok := NewBatchingEmbeddingClient(provider, EmbeddingBatchConfig{
					BatchSize: batchSize, MaxWait: maxWait, MaxInFlight: 1,
				}, nil)
				if !ok {
					t.Fatal("batch client was not enabled")
				}

				errs := make([]error, tt.inputs)

				var waitGroup sync.WaitGroup

				// A failed check exits early: flush what is pending so no caller is left blocked, or the
				// bubble panics and the rest of the package's tests do not run.
				t.Cleanup(func() {
					_ = batcher.Shutdown(context.Background())

					waitGroup.Wait()
				})

				for i := range tt.inputs {
					waitGroup.Go(func() {
						_, errs[i] = batcher.CreateEmbedding(context.Background(), fmt.Sprintf("input-%d", i))
					})
				}

				// Every caller is queued and every full batch has been sent; no fake time has passed.
				synctest.Wait()

				full := tt.inputs / batchSize
				if got := batchSizes(provider); !reflect.DeepEqual(got, tt.want[:full]) {
					t.Fatalf("before MaxWait: batch sizes = %v, want %v", got, tt.want[:full])
				}

				// Just before MaxWait the remainder must still be waiting: a timer that fires early fails here.
				time.Sleep(maxWait - time.Nanosecond)
				synctest.Wait()

				if got := batchSizes(provider); !reflect.DeepEqual(got, tt.want[:full]) {
					t.Fatalf("just before MaxWait: batch sizes = %v, want %v", got, tt.want[:full])
				}

				// At MaxWait exactly, with no further fake time: a timer that fires late fails here.
				time.Sleep(time.Nanosecond)
				synctest.Wait()

				if got := batchSizes(provider); !reflect.DeepEqual(got, tt.want) {
					t.Fatalf("at MaxWait: batch sizes = %v, want %v", got, tt.want)
				}

				waitGroup.Wait()

				if provider.queryCalls != 0 || provider.singleCalls != 0 {
					t.Fatalf("query calls = %d, single calls = %d, want 0/0", provider.queryCalls, provider.singleCalls)
				}

				for i, err := range errs {
					if err != nil {
						t.Fatalf("input %d error = %v", i, err)
					}
				}

				seen := map[string]int{}

				for _, batch := range provider.batches {
					for _, input := range batch {
						seen[input]++
					}
				}

				if len(seen) != tt.inputs {
					t.Fatalf("provider saw %d distinct inputs, want %d", len(seen), tt.inputs)
				}

				for input, calls := range seen {
					if calls != 1 {
						t.Fatalf("input %q sent %d times, want once", input, calls)
					}
				}
			})
		})
	}
}

// batchSizes returns the size of each provider batch call, in call order.
func batchSizes(provider *batcherTestClient) []int {
	provider.mu.Lock()
	defer provider.mu.Unlock()

	sizes := make([]int, len(provider.batches))
	for i, batch := range provider.batches {
		sizes[i] = len(batch)
	}

	return sizes
}

// TestBatchingEmbeddingClientDoesNotFanOutSharedFailures prevents extra provider calls on
// shared failures, including errors carrying both rate-limit and terminal classifications.
func TestBatchingEmbeddingClientDoesNotFanOutSharedFailures(t *testing.T) {
	rateLimit := huberrors.NewRateLimitError(45*time.Second, errors.New("429"))
	tests := []struct {
		name    string
		err     error
		vectors [][]float32
		wantErr error
	}{
		{name: "rate limit", err: rateLimit, wantErr: rateLimit},
		{name: "rate limit wrapping terminal", err: huberrors.NewRateLimitError(45*time.Second,
			huberrors.NewTerminalProviderError(huberrors.TerminalReasonLength, errors.New("length")))},
		{name: "terminal wrapping rate limit", err: huberrors.NewTerminalProviderError(
			huberrors.TerminalReasonLength, rateLimit)},
		{name: "server error", err: errors.New("503 service unavailable")},
		{name: "timeout", err: fmt.Errorf("provider timeout: %w", context.DeadlineExceeded)},
		{name: "malformed response", vectors: [][]float32{{1}}, wantErr: ErrEmbeddingBatchResultCount},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider := &batcherTestClient{batchErr: test.err, batchVectors: test.vectors}

			batcher, ok := NewBatchingEmbeddingClient(provider, EmbeddingBatchConfig{
				BatchSize: 3, MaxWait: time.Second, MaxInFlight: 1,
			}, nil)
			if !ok {
				t.Fatal("batch client was not enabled")
			}

			errs := make([]error, 3)

			var waitGroup sync.WaitGroup
			for i := range errs {
				waitGroup.Go(func() {
					_, errs[i] = batcher.CreateEmbedding(context.Background(), "document")
				})
			}

			waitGroup.Wait()

			wantErr := test.wantErr
			if wantErr == nil {
				wantErr = test.err
			}

			for i, err := range errs {
				if !errors.Is(err, wantErr) {
					t.Fatalf("input %d error = %v, want %v", i, err, wantErr)
				}

				if test.name == "rate limit" {
					var limited *huberrors.RateLimitError
					if !errors.As(err, &limited) || limited.RetryAfter != 45*time.Second {
						t.Fatalf("input %d error = %v, want typed rate limit with 45s retry hint", i, err)
					}
				}
			}

			provider.mu.Lock()
			defer provider.mu.Unlock()

			if len(provider.batches) != 1 || provider.singleCalls != 0 {
				t.Fatalf("batches=%d single calls=%d, want 1/0", len(provider.batches), provider.singleCalls)
			}
		})
	}
}

func TestBatchingEmbeddingClientCancellationDoesNotPoisonPeers(t *testing.T) {
	provider := &batcherTestClient{}
	batcher, _ := NewBatchingEmbeddingClient(provider, EmbeddingBatchConfig{
		BatchSize: 8, MaxWait: 20 * time.Millisecond, MaxInFlight: 1,
	}, nil)

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancelledDone := make(chan error, 1)

	go func() {
		_, err := batcher.CreateEmbedding(cancelledCtx, "cancelled")
		cancelledDone <- err
	}()

	cancel()

	peer, err := batcher.CreateEmbedding(context.Background(), "peer")
	if err != nil || !reflect.DeepEqual(peer, []float32{4}) {
		t.Fatalf("peer result = %v, %v", peer, err)
	}

	if err := <-cancelledDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled error = %v", err)
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()

	if len(provider.batches) != 1 || !reflect.DeepEqual(provider.batches[0], []string{"peer"}) {
		t.Fatalf("provider batches = %v, want only active peer", provider.batches)
	}
}

func TestBatchingEmbeddingClientShutdownFlushesAndCloses(t *testing.T) {
	provider := &batcherTestClient{}
	batcher, _ := NewBatchingEmbeddingClient(provider, EmbeddingBatchConfig{
		BatchSize: 8, MaxWait: time.Hour, MaxInFlight: 1,
	}, nil)

	done := make(chan error, 1)

	go func() {
		_, err := batcher.CreateEmbedding(context.Background(), "pending")
		done <- err
	}()

	deadline := time.Now().Add(time.Second)

	for {
		batcher.mu.Lock()
		pending := len(batcher.pending)
		batcher.mu.Unlock()

		if pending == 1 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("request did not enter the pending batch")
		}

		runtime.Gosched()
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	if err := batcher.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	if err := <-done; err != nil {
		t.Fatalf("pending request error = %v", err)
	}

	if _, err := batcher.CreateEmbedding(context.Background(), "late"); !errors.Is(err, ErrEmbeddingBatcherClosed) {
		t.Fatalf("late request error = %v, want closed", err)
	}
}

type concurrencyTrackingEmbeddingClient struct {
	active  atomic.Int32
	maximum atomic.Int32
	started chan<- struct{}
	release <-chan struct{}
}

func (c *concurrencyTrackingEmbeddingClient) CreateEmbedding(context.Context, string) ([]float32, error) {
	return []float32{1}, nil
}

func (c *concurrencyTrackingEmbeddingClient) CreateEmbeddingForQuery(context.Context, string) ([]float32, error) {
	return []float32{1}, nil
}

func (c *concurrencyTrackingEmbeddingClient) CreateEmbeddings(
	ctx context.Context,
	inputs []string,
) ([][]float32, error) {
	active := c.active.Add(1)
	defer c.active.Add(-1)

	for {
		maximum := c.maximum.Load()
		if active <= maximum || c.maximum.CompareAndSwap(maximum, active) {
			break
		}
	}

	select {
	case c.started <- struct{}{}:
	default:
	}

	select {
	case <-c.release:
	case <-ctx.Done():
		return nil, fmt.Errorf("test provider: %w", ctx.Err())
	}

	vectors := make([][]float32, len(inputs))
	for i := range inputs {
		vectors[i] = []float32{1}
	}

	return vectors, nil
}

type singleOnlyEmbeddingClient struct{}

func (singleOnlyEmbeddingClient) CreateEmbedding(context.Context, string) ([]float32, error) {
	return []float32{1}, nil
}

func (singleOnlyEmbeddingClient) CreateEmbeddingForQuery(context.Context, string) ([]float32, error) {
	return []float32{1}, nil
}

func TestNewBatchingEmbeddingClientFallback(t *testing.T) {
	if _, ok := NewBatchingEmbeddingClient(singleOnlyEmbeddingClient{}, EmbeddingBatchConfig{BatchSize: 8}, nil); ok {
		t.Fatal("non-batch provider must retain single-request behavior")
	}

	if _, ok := NewBatchingEmbeddingClient(&batcherTestClient{}, EmbeddingBatchConfig{BatchSize: 1}, nil); ok {
		t.Fatal("batch size 1 must disable batching")
	}
}

func TestBatchingEmbeddingClientLimitsConcurrentProviderRequests(t *testing.T) {
	const maxInFlight = 12

	started := make(chan struct{}, maxInFlight+1)
	release := make(chan struct{})
	provider := &concurrencyTrackingEmbeddingClient{started: started, release: release}

	batcher, ok := NewBatchingEmbeddingClient(provider, EmbeddingBatchConfig{
		BatchSize: 2, MaxWait: time.Second, MaxInFlight: maxInFlight,
	}, nil)
	if !ok {
		t.Fatal("batch client was not enabled")
	}

	const requestCount = maxInFlight * 4

	var waitGroup sync.WaitGroup
	for i := range requestCount {
		waitGroup.Go(func() {
			if _, err := batcher.CreateEmbedding(context.Background(), fmt.Sprintf("input-%d", i)); err != nil {
				t.Errorf("CreateEmbedding() error = %v", err)
			}
		})
	}

	deadline := time.After(2 * time.Second)

	for range maxInFlight {
		select {
		case <-started:
		case <-deadline:
			close(release)
			waitGroup.Wait()
			t.Fatal("provider requests did not reach the configured concurrency")
		}
	}

	select {
	case <-started:
		close(release)
		waitGroup.Wait()
		t.Fatalf("provider exceeded MaxInFlight=%d", maxInFlight)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	waitGroup.Wait()

	if got := provider.maximum.Load(); got != maxInFlight {
		t.Fatalf("maximum concurrent provider requests = %d, want %d", got, maxInFlight)
	}
}
