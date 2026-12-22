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
