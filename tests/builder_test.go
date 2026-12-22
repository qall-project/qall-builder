package tests

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qall-project/qall-builder/pkg/core"
	"github.com/qall-project/qall-builder/pkg/dockerfile"
	"github.com/qall-project/qall-builder/pkg/object"
	dataobject "github.com/qall-project/qall-data/go/pkg/object"
)

type stubBackend struct {
	buildDelay     time.Duration
	buildErr       error
	activeBuilds   atomic.Int32
	maxConcurrent  atomic.Int32
	buildCalls     atomic.Int32
	pruneCalls     atomic.Int32
	lastKeepDur    time.Duration
	lastKeepBytes  int64
	mu             sync.Mutex
	builtImageTags []string
}

func (s *stubBackend) Build(ctx context.Context, _ object.BuildRequest, imageTag, _, _ string) (object.BuildResult, error) {
	s.buildCalls.Add(1)
	cur := s.activeBuilds.Add(1)
	for {
		prev := s.maxConcurrent.Load()
		if cur <= prev || s.maxConcurrent.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer s.activeBuilds.Add(-1)

	select {
	case <-ctx.Done():
		return object.BuildResult{}, ctx.Err()
	case <-time.After(s.buildDelay):
	}

	if s.buildErr != nil {
		return object.BuildResult{}, s.buildErr
	}

	s.mu.Lock()
	s.builtImageTags = append(s.builtImageTags, imageTag)
	s.mu.Unlock()

	return object.BuildResult{
		ImageTag:    imageTag,
		ImageDigest: "sha256:0123456789abcdef",
	}, nil
}

func (s *stubBackend) Prune(_ context.Context, keepDuration time.Duration, keepBytes int64) (int64, error) {
	s.pruneCalls.Add(1)
	s.mu.Lock()
	s.lastKeepDur = keepDuration
	s.lastKeepBytes = keepBytes
	s.mu.Unlock()

	return 1024 * 1024, nil
}

type stubImageChecker struct {
	mu       sync.Mutex
	existing map[string]bool
	calls    atomic.Int32
}

func (c *stubImageChecker) ImageExists(_ context.Context, imageTag string) (bool, error) {
	c.calls.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.existing[imageTag], nil
}

func TestBuilder_ValidationErrors(t *testing.T) {
	backend := &stubBackend{}
	gen := dockerfile.NewGenerator()

	if _, err := core.NewCore(nil, gen, core.Config{}, nil); err == nil {
		t.Fatal("expected error when backend is nil")
	}
	if _, err := core.NewCore(backend, nil, core.Config{}, nil); err == nil {
		t.Fatal("expected error when generator is nil")
	}

	b, err := core.NewCore(backend, gen, core.Config{}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := b.Build(context.Background(), object.BuildRequest{}); err == nil {
		t.Fatal("expected error when TargetImageName is empty")
	}
}

func TestBuilder_ConcurrencyBoundAndSingleflightDeduplication(t *testing.T) {
	backend := &stubBackend{buildDelay: 40 * time.Millisecond}
	b, err := core.NewCore(backend, dockerfile.NewGenerator(), core.Config{
		MaxConcurrency: 2,
	}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 6 concurrent builds across 3 distinct dependency sets (1 payload duplicated 4 times)
	requests := []dataobject.Payload{
		{Image: "python:3.11-slim", Requirements: []string{"numpy"}},
		{Image: "python:3.11-slim", Requirements: []string{"numpy"}},
		{Image: "python:3.11-slim", Requirements: []string{"numpy"}},
		{Image: "python:3.11-slim", Requirements: []string{"numpy"}},
		{Image: "python:3.11-slim", Requirements: []string{"scipy"}},
		{Image: "python:3.11-slim", Requirements: []string{"qiskit"}},
	}

	var wg sync.WaitGroup
	results := make([]object.BuildResult, len(requests))
	errs := make([]error, len(requests))

	for i, payload := range requests {
		wg.Add(1)
		go func(idx int, pl dataobject.Payload) {
			defer wg.Done()
			results[idx], errs[idx] = b.Build(context.Background(), object.BuildRequest{
				TargetImageName: "qall-task",
				Payload:         pl,
			})
		}(i, payload)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("request[%d] failed: %v", i, err)
		}
		if results[i].ImageDigest != "sha256:0123456789abcdef" {
			t.Fatalf("request[%d] got unexpected digest %q", i, results[i].ImageDigest)
		}
	}

	if backend.maxConcurrent.Load() > 2 {
		t.Fatalf("exceeded MaxConcurrency=2: observed %d parallel builds", backend.maxConcurrent.Load())
	}
	if backend.buildCalls.Load() != 3 {
		t.Fatalf("expected 3 deduplicated backend calls, got %d", backend.buildCalls.Load())
	}
}

func TestBuilder_ImageCheckerCacheHitAndForceRebuild(t *testing.T) {
	gen := dockerfile.NewGenerator()
	payload := dataobject.Payload{Image: "python:3.11-slim", Requirements: []string{"torch"}}
	expectedTag, err := gen.ComputeImageTag("qall-task", payload, "")
	if err != nil {
		t.Fatal(err)
	}

	checker := &stubImageChecker{
		existing: map[string]bool{expectedTag: true},
	}
	backend := &stubBackend{}

	b, err := core.NewCore(backend, gen, core.Config{
		MaxConcurrency: 2,
		ImageChecker:   checker,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Existing image -> skipped without invoking backend
	res, err := b.Build(context.Background(), object.BuildRequest{
		TargetImageName: "qall-task",
		Payload:         payload,
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !res.Cached || res.ImageTag != expectedTag {
		t.Fatalf("expected Cached=true for %q, got %+v", expectedTag, res)
	}

	if backend.buildCalls.Load() != 0 {
		t.Fatalf("expected 0 backend calls on cache hit, got %d", backend.buildCalls.Load())
	}

	// 2. ForceRebuild=true -> bypasses checker and executes backend build
	resForced, err := b.Build(context.Background(), object.BuildRequest{
		TargetImageName: "qall-task",
		Payload:         payload,
		ForceRebuild:    true,
	})

	if err != nil {
		t.Fatalf("unexpected error on ForceRebuild: %v", err)
	}

	if resForced.Cached {
		t.Fatalf("expected Cached=false when ForceRebuild=true")
	}

	if backend.buildCalls.Load() != 1 {
		t.Fatalf("expected 1 backend call on ForceRebuild, got %d", backend.buildCalls.Load())
	}
}

func TestBuilder_ContextCancellationWhileWaitingForSlot(t *testing.T) {
	backend := &stubBackend{buildDelay: 150 * time.Millisecond}
	b, err := core.NewCore(backend, dockerfile.NewGenerator(), core.Config{
		MaxConcurrency: 1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Occupy the single concurrency slot
	doneFirst := make(chan struct{})
	go func() {
		defer close(doneFirst)
		_, _ = b.Build(context.Background(), object.BuildRequest{
			TargetImageName: "qall-task",
			Payload:         dataobject.Payload{Image: "python:3.11-slim"},
		})
	}()

	time.Sleep(15 * time.Millisecond)

	// Second distinct build cancels while queued on the semaphore
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err = b.Build(ctx, object.BuildRequest{
		TargetImageName: "qall-task",
		Payload:         dataobject.Payload{Image: "python:3.12-slim"},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	<-doneFirst
}

func TestBuilder_RunGCAndBackgroundWorker(t *testing.T) {
	backend := &stubBackend{}
	b, err := core.NewCore(backend, dockerfile.NewGenerator(), core.Config{
		GCInterval:     25 * time.Millisecond,
		GCKeepDuration: 12 * time.Hour,
		GCKeepBytes:    5 * 1024 * 1024 * 1024,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	reclaimed, err := b.RunGC(context.Background())
	if err != nil {
		t.Fatalf("RunGC failed: %v", err)
	}

	if reclaimed != 1024*1024 {
		t.Fatalf("unexpected reclaimed bytes: %d", reclaimed)
	}

	if backend.lastKeepDur != 12*time.Hour || backend.lastKeepBytes != 5*1024*1024*1024 {
		t.Fatalf("unexpected GC keep options: dur=%v bytes=%d", backend.lastKeepDur, backend.lastKeepBytes)
	}

	ctx, cancel := context.WithCancel(context.Background())
	doneWorker := make(chan struct{})
	go func() {
		defer close(doneWorker)
		b.StartGCWorker(ctx)
	}()

	time.Sleep(65 * time.Millisecond)
	cancel()
	<-doneWorker

	if backend.pruneCalls.Load() < 2 {
		t.Fatalf("expected background GC worker to prune at least once, total prune calls=%d", backend.pruneCalls.Load())
	}
}
