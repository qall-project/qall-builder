package core

import (
	"context"
	"time"

	"github.com/qall-project/qall-builder/pkg/object"
)

type Backend interface {
	Build(ctx context.Context, req object.BuildRequest, imageTag, contextDir, dockerfilePath string) (object.BuildResult, error)
	Prune(ctx context.Context, keepDuration time.Duration, keepBytes int64) (int64, error)
}

type DockerfileGenerator interface {
	ComputeImageTag(targetImageName string, payload object.BuildPayload, devDir string) (string, error)
	PrepareContext(workDir string, payload object.BuildPayload, devDir string) (string, error)
}

// ImageChecker optionally checks whether imageTag already exists before triggering a build.
type ImageChecker interface {
	ImageExists(ctx context.Context, imageTag string) (bool, error)
}
