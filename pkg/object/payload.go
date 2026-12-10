package object

const (
	// ManagedLabelKey identifies build cache layers and images created by qall-builder.
	ManagedLabelKey   = "org.qall.managed"
	ManagedLabelValue = "true"
)

type OutputMode string

const (
	// OutputModeLocal loads the built image into the local container daemon (qall-daemon).
	OutputModeLocal OutputMode = "local"
	// OutputModeRegistry pushes the built image directly to a remote OCI registry (build-worker).
	OutputModeRegistry OutputMode = "registry"
	// OutputModeOCIArchive writes an OCI image archive to LocalOutputPath
	// (useful for serving built images directly from a build-worker HTTP/OCI endpoint).
	OutputModeOCIArchive OutputMode = "oci_archive"
)

// BuildPayload mirrors the Qall TaskPayload / WorkerPayload block representation.
type BuildPayload struct {
	Type               string   // e.g. "task_payload" or "worker_payload"
	CodeFormat         string   // e.g. "qall v1"
	Code               string   // Task/worker payload (mounted at runtime via /registry, not baked unless custom Dockerfile)
	Requirements       []string // Python packages passed as `--with` to `uv tool install`
	Image              string   // Base image (defaults to "python:3.11-slim" when empty)
	RuntimeQallVersion string   // Pinned qall SDK version (e.g. "0.4.2")
	Dockerfile         string   // Optional raw Dockerfile; when non-empty, Image, Requirements, and RuntimeQallVersion are ignored
}
