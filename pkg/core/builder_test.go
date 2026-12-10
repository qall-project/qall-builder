package core_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qall-project/qall-builder/pkg/core"
	"github.com/qall-project/qall-builder/pkg/dockerfile"
	"github.com/qall-project/qall-builder/pkg/object"
)

type fakeBackend struct {
	delay       time.Duration
	active      atomic.Int32
	maxObserved atomic.Int32
	totalCalls  atomic.Int32
}

func (f *fakeBackend) Build(ctx context.Context, _ object.BuildRequest, imageTag, _, _ string) (object.BuildResult, error) {
	f.totalCalls.Add(1)
	cur := f.active.Add(1)
	for {
		prev := f.maxObserved.Load()
		if cur <= prev || f.maxObserved.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer f.active.Add(-1)

	select {
	case <-ctx.Done():
		return object.BuildResult{}, ctx.Err()
	case <-time.After(f.delay):
		return object.BuildResult{ImageTag: imageTag, ImageDigest: "sha256:abcdef"}, nil
	}
}

func (f *fakeBackend) Prune(_ context.Context, _ time.Duration, _ int64) (int64, error) {
	return 8192, nil
}

func TestGenerator_MatchesDaemonRecipeAndRawOverride(t *testing.T) {
	gen := dockerfile.NewGenerator()

	// 1. Standard TaskPayload -> exact uv + python 3.13 + --with recipe, no ENTRYPOINT
	rendered, err := gen.Render(object.BuildPayload{
		Image:              "python:3.11-slim",
		RuntimeQallVersion: "0.5.0",
		Requirements:       []string{"numpy==2.1.0\nscipy", "qiskit"},
	}, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedFragments := []string{
		"FROM python:3.11-slim",
		`LABEL org.qall.managed="true"`,
		"WORKDIR /qall-workspace",
		"RUN uv python install 3.13",
		"RUN uv tool install qall==0.5.0 --python 3.13 --with numpy==2.1.0 --with scipy --with qiskit",
	}
	for _, frag := range expectedFragments {
		if !strings.Contains(rendered, frag) {
			t.Fatalf("missing expected fragment %q in Dockerfile:\n%s", frag, rendered)
		}
	}
	if strings.Contains(rendered, "ENTRYPOINT") {
		t.Fatalf("Dockerfile must not contain ENTRYPOINT:\n%s", rendered)
	}

	// 2. Raw Dockerfile override -> ignores Image, Requirements, RuntimeQallVersion
	rawRendered, err := gen.Render(object.BuildPayload{
		Image:              "ignored:latest",
		RuntimeQallVersion: "9.9.9",
		Requirements:       []string{"ignored-pkg"},
		Dockerfile:         "FROM nvidia/cuda:12.4.1-runtime-ubuntu22.04\nRUN pip install torch",
	}, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(rawRendered, "ignored") ||
		!strings.Contains(rawRendered, "FROM nvidia/cuda:12.4.1-runtime-ubuntu22.04") ||
		!strings.Contains(rawRendered, `LABEL org.qall.managed="true"`) {
		t.Fatalf("unexpected raw Dockerfile rendering:\n%s", rawRendered)
	}
}

func TestBuilder_ConcurrencyAndSingleflight(t *testing.T) {
	backend := &fakeBackend{delay: 30 * time.Millisecond}
	b, err := core.NewBuilder(backend, dockerfile.NewGenerator(), core.Config{MaxConcurrency: 2}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var wg sync.WaitGroup
	// Two identical payloads (same computed tag) + two distinct payloads
	payloads := []object.BuildPayload{
		{Image: "python:3.11-slim", Requirements: []string{"numpy"}},
		{Image: "python:3.11-slim", Requirements: []string{"numpy"}},
		{Image: "python:3.11-slim", Requirements: []string{"scipy"}},
		{Image: "python:3.11-slim", Requirements: []string{"qiskit"}},
	}

	for _, p := range payloads {
		wg.Add(1)
		go func(pl object.BuildPayload) {
			defer wg.Done()
			res, err := b.Build(context.Background(), object.BuildRequest{
				TargetImageName: "qall-task",
				Payload:         pl,
			})
			if err != nil {
				t.Errorf("build failed: %v", err)
			}
			if !strings.HasPrefix(res.ImageTag, "qall-task:") {
				t.Errorf("unexpected image tag %q", res.ImageTag)
			}
		}(p)
	}
	wg.Wait()

	if backend.maxObserved.Load() > 2 {
		t.Fatalf("exceeded MaxConcurrency=2: observed %d", backend.maxObserved.Load())
	}
	if backend.totalCalls.Load() != 3 {
		t.Fatalf("expected 3 deduplicated backend calls, got %d", backend.totalCalls.Load())
	}
}
