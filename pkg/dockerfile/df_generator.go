package dockerfile

import (
	"github.com/qall-project/qall-data/go/pkg/object"
)

type DockerfileGenerator interface {
	ComputeImageTag(targetImageName string, payload object.Payload, devDir string) (string, error)
	PrepareContext(workDir string, payload object.Payload, devDir string) (string, error)
}
