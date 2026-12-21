package core

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/qall-project/qall-builder/pkg/builder"
	"github.com/qall-project/qall-builder/pkg/dockerfile"
	"github.com/qall-project/qall-builder/pkg/object"
)

type Config struct {
	// MaxConcurrency limits simultaneous image builds on this node.
	MaxConcurrency int

	// GCInterval sets how often the background LRU garbage collector runs.
	// Set to 0 to disable automatic background GC.
	GCInterval time.Duration

	// GCKeepDuration retains Qall cache layers used within this window.
	GCKeepDuration time.Duration

	// GCKeepBytes sets the target disk cache budget retained for Qall layers.
	GCKeepBytes int64

	// ImageChecker is an optional hook (e.g. Docker ImageInspect or OCI HEAD) to skip builds
	// when the content-addressed image tag already exists.
	ImageChecker builder.ImageChecker
}

func (c *Config) setDefaults() {
	if c.MaxConcurrency <= 0 {
		c.MaxConcurrency = 2
	}

	if c.GCKeepDuration <= 0 {
		c.GCKeepDuration = 24 * time.Hour
	}

	if c.GCKeepBytes <= 0 {
		c.GCKeepBytes = 20 * 1024 * 1024 * 1024 // 20 GiB
	}
}

type inflightCall struct {
	done chan struct{}
	res  object.BuildResult
	err  error
}

type Core struct {
	builder   builder.ImageBuilder
	generator dockerfile.DockerfileGenerator
	cfg       Config
	sem       chan struct{}
	logger    *slog.Logger

	mu       sync.Mutex
	inflight map[string]*inflightCall
}

func NewCore(builder builder.ImageBuilder, generator dockerfile.DockerfileGenerator, cfg Config, logger *slog.Logger) (*Core, error) {
	if builder == nil {
		return nil, fmt.Errorf("Core: builder cannot be nil")
	}
	if generator == nil {
		return nil, fmt.Errorf("Core: dockerfile generator cannot be nil")
	}
	cfg.setDefaults()
	if logger == nil {
		logger = slog.Default()
	}

	return &Core{
		builder:   builder,
		generator: generator,
		cfg:       cfg,
		sem:       make(chan struct{}, cfg.MaxConcurrency),
		logger:    logger,
		inflight:  make(map[string]*inflightCall),
	}, nil
}

// Build computes the content-addressed imageTag, deduplicates concurrent builds for that tag,
// checks whether it already exists (unless ForceRebuild is set), enforces MaxConcurrency,
// and executes the build.
func (b *Core) Build(ctx context.Context, req object.BuildRequest) (object.BuildResult, error) {
	imageTag, err := b.generator.ComputeImageTag(req.TargetImageName, req.Payload, req.DevDir)
	if err != nil {
		return object.BuildResult{}, err
	}

	// Singleflight deduplication on the computed content-addressed imageTag.
	b.mu.Lock()
	if existing, ok := b.inflight[imageTag]; ok {
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return object.BuildResult{}, ctx.Err()
		case <-existing.done:
			return existing.res, existing.err
		}
	}
	call := &inflightCall{done: make(chan struct{})}
	b.inflight[imageTag] = call
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		delete(b.inflight, imageTag)
		b.mu.Unlock()
		close(call.done)
	}()

	// Fast-path: skip build if the image already exists locally or in the registry.
	if !req.ForceRebuild && b.cfg.ImageChecker != nil {
		exists, checkErr := b.cfg.ImageChecker.ImageExists(ctx, imageTag)
		if checkErr == nil && exists {
			b.logger.Info("image already exists, skipping build", slog.String("image_tag", imageTag))
			res := object.BuildResult{
				ImageTag: imageTag,
				Cached:   true,
			}
			call.res = res
			return res, nil
		}
	}

	// Acquire a build concurrency slot while respecting context cancellation.
	select {
	case <-ctx.Done():
		call.err = ctx.Err()
		return object.BuildResult{}, call.err
	case b.sem <- struct{}{}:
		defer func() { <-b.sem }()
	}

	// Re-check after acquiring the semaphore in case another worker finished while waiting.
	if !req.ForceRebuild && b.cfg.ImageChecker != nil {
		exists, checkErr := b.cfg.ImageChecker.ImageExists(ctx, imageTag)
		if checkErr == nil && exists {
			res := object.BuildResult{
				ImageTag: imageTag,
				Cached:   true,
			}
			call.res = res
			return res, nil
		}
	}

	tmpDir, err := os.MkdirTemp("", "qall-build-*")
	if err != nil {
		call.err = fmt.Errorf("create temp build dir: %w", err)
		return object.BuildResult{}, call.err
	}
	defer os.RemoveAll(tmpDir)

	dockerfilePath, err := b.generator.PrepareContext(tmpDir, req.Payload, req.DevDir)
	if err != nil {
		call.err = err
		return object.BuildResult{}, err
	}

	res, err := b.builder.Build(ctx, req, imageTag, tmpDir, dockerfilePath)
	call.res = res
	call.err = err
	return res, err
}

// RunGC triggers a single label-scoped LRU garbage collection pass.
func (b *Core) RunGC(ctx context.Context) (int64, error) {
	reclaimed, err := b.builder.Prune(ctx, b.cfg.GCKeepDuration, b.cfg.GCKeepBytes)
	if err != nil {
		return 0, err
	}
	b.logger.Info("qall build cache GC completed", slog.Int64("reclaimed_bytes", reclaimed))
	return reclaimed, nil
}

// StartGCWorker runs periodic label-scoped LRU garbage collection until ctx is canceled.
func (b *Core) StartGCWorker(ctx context.Context) {
	if b.cfg.GCInterval <= 0 {
		return
	}

	ticker := time.NewTicker(b.cfg.GCInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			gcCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			if _, err := b.RunGC(gcCtx); err != nil {
				b.logger.Warn("periodic qall build cache GC failed", slog.Any("error", err))
			}
			cancel()
		}
	}
}
