package object

import "io"

type RegistryAuth struct {
	ServerAddress string
	Username      string
	Password      string
}

type BuildRequest struct {
	Payload         BuildPayload
	TargetImageName string        // Repository / image name without tag (e.g. "qall-task" or "rg.fr-par.scw.cloud/uncs/qall-task")
	DevDir          string        // Optional local qall SDK directory (used in local dev mode instead of PyPI)
	ForceRebuild    bool          // When true, bypasses local/registry existence check
	OutputMode      OutputMode    // local | registry | oci_archive
	LocalOutputPath string        // Used when OutputMode == OutputModeOCIArchive
	RegistryAuth    *RegistryAuth // Optional credentials when OutputMode == OutputModeRegistry
	LogWriter       io.Writer     // Optional stream for build logs
}

type BuildResult struct {
	ImageTag    string // Full content-addressed tag, e.g. "qall-task:a1b2c3d4e5f60708"
	ImageDigest string // OCI manifest digest (sha256:...)
	Cached      bool   // True when an existing image matched the tag and build was skipped
}
