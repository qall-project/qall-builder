package dockerfile

import (
	"github.com/qall-project/qall-builder/pkg/object"
)

type DockerfileGenerator interface {
	ComputeImageTag(targetImageName string, payload object.BuildPayload, devDir string) (string, error)
	PrepareContext(workDir string, payload object.BuildPayload, devDir string) (string, error)
}
