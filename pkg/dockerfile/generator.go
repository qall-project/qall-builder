package dockerfile

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	buildobject "github.com/qall-project/qall-builder/pkg/object"
	"github.com/qall-project/qall-data/go/pkg/object"
)

const DefaultBaseImage = "python:3.13-slim"

type Generator struct{}

func NewGenerator() *Generator {
	return &Generator{}
}

// ComputeImageTag computes the deterministic content-addressed image tag (<targetImageName>:<sha256[:16]>)
// matching the exact cache key semantics of qall-daemon.
func (g *Generator) ComputeImageTag(targetImageName string, payload object.Payload, devDir string) (string, error) {
	if strings.TrimSpace(targetImageName) == "" {
		return "", fmt.Errorf("dockerfile generator: targetImageName is required")
	}

	var hashInput string
	if raw := strings.TrimSpace(payload.Dockerfile); raw != "" {
		hashInput = fmt.Sprintf("raw-dockerfile:%s", raw)
	} else {
		baseImage := resolveBaseImage(payload.Image)
		hashInput = fmt.Sprintf(
			"%s|qall:%s|%s",
			baseImage,
			strings.TrimSpace(payload.RuntimeQallVersion),
			strings.Join(payload.Requirements, "|"),
		)
	}

	if devDir != "" {
		fingerprint, err := hashDirContent(devDir)
		if err != nil {
			return "", fmt.Errorf("fingerprint dev dir %q: %w", devDir, err)
		}
		hashInput = fmt.Sprintf("%s|dev:%x", hashInput, fingerprint)
	}

	sum := sha256.Sum256([]byte(hashInput))
	return fmt.Sprintf("%s:%s", targetImageName, hex.EncodeToString(sum[:])[:16]), nil
}

// PrepareContext writes the generated (or raw) Dockerfile and optional local SDK sources into workDir,
// returning the path to the Dockerfile.
func (g *Generator) PrepareContext(workDir string, payload object.Payload, devDir string) (string, error) {
	if workDir == "" {
		return "", fmt.Errorf("dockerfile generator: workDir is required")
	}

	content, err := g.Render(payload, devDir != "")
	if err != nil {
		return "", err
	}

	dockerfilePath := filepath.Join(workDir, "Dockerfile")
	if err := os.WriteFile(dockerfilePath, []byte(content), 0600); err != nil {
		return "", fmt.Errorf("write Dockerfile: %w", err)
	}

	if devDir != "" && strings.TrimSpace(payload.Dockerfile) == "" {
		dstQallDir := filepath.Join(workDir, "qall")
		if err := copyFilteredDir(devDir, dstQallDir); err != nil {
			return "", fmt.Errorf("copy local qall SDK into build context: %w", err)
		}
	}

	return dockerfilePath, nil
}

// Render produces the exact Dockerfile expected by qall task/worker containers.
// ENTRYPOINT is intentionally omitted because qall-daemon sets Cmd/Entrypoint at container start.
func (g *Generator) Render(payload object.Payload, useLocalDevSDK bool) (string, error) {
	managedLabel := fmt.Sprintf("LABEL %s=%q\n", buildobject.ManagedLabelKey, buildobject.ManagedLabelValue)

	// When a raw Dockerfile is provided, ignore Image, Requirements, and RuntimeQallVersion.
	if raw := strings.TrimSpace(payload.Dockerfile); raw != "" {
		return strings.TrimRight(raw, "\n") + "\n" + managedLabel, nil
	}

	baseImage := resolveBaseImage(payload.Image)
	if err := validateSimpleToken("base image", baseImage, false); err != nil {
		return "", err
	}

	if err := validateSimpleToken("runtime_qall_version", strings.TrimSpace(payload.RuntimeQallVersion), true); err != nil {
		return "", err
	}

	var dockerfile strings.Builder
	fmt.Fprintf(&dockerfile, "FROM %s\n", baseImage)
	dockerfile.WriteString(managedLabel)
	dockerfile.WriteString("WORKDIR /qall-workspace\n")
	dockerfile.WriteString("RUN apt-get update && apt-get install -y curl ca-certificates && rm -rf /var/lib/apt/lists/*\n")
	dockerfile.WriteString("ADD https://astral.sh/uv/install.sh /uv-install.sh\n")
	dockerfile.WriteString("RUN sh /uv-install.sh && rm /uv-install.sh\n")
	dockerfile.WriteString("ENV PATH=\"/root/.local/bin:$PATH\"\n")

	var toolInstall string

	qallVersion := strings.TrimSpace(payload.RuntimeQallVersion)
	if err := validateSimpleToken("runtime_qall_version", qallVersion, true); err != nil {
		return "", err
	}

	if useLocalDevSDK {
		dockerfile.WriteString("COPY qall /qall-workspace/qall\n")
		dockerfile.WriteString(
			"RUN uv export --project /qall-workspace/qall --frozen --format requirements-txt" +
				" --no-hashes --no-dev --no-emit-workspace > /qall-constraints.txt\n",
		)
		toolInstall = "RUN uv tool install /qall-workspace/qall --python 3.13 --constraints /qall-constraints.txt"
	} else {
		toolInstall = fmt.Sprintf(
			"RUN uv tool install %s --python 3.13",
			shellQuoteSingle("qall"+qallVersionArg(qallVersion)),
		)
	}

	var quotedReqs []string
	for _, reqGroup := range payload.Requirements {
		safeRequirements := strings.ReplaceAll(reqGroup, "\n", " ")
		safeRequirements = strings.ReplaceAll(safeRequirements, "\r", " ")

		for _, req := range strings.Fields(safeRequirements) {
			quotedReqs = append(quotedReqs, shellQuoteSingle(req))
		}
	}

	if len(quotedReqs) > 0 {
		// System libs required by common scientific/vision dependencies (e.g., opencv)
		dockerfile.WriteString("RUN apt-get update && apt-get install -y libgl1 libglib2.0-0 && rm -rf /var/lib/apt/lists/*\n")
		for _, qReq := range quotedReqs {
			toolInstall += " --with " + qReq
		}
	}

	dockerfile.WriteString("RUN uv python install 3.13\n")
	dockerfile.WriteString(toolInstall + "\n")

	return dockerfile.String(), nil
}

func resolveBaseImage(img string) string {
	if trimmed := strings.TrimSpace(img); trimmed != "" {
		return trimmed
	}
	return DefaultBaseImage
}

func qallVersionArg(qallVersion string) string {
	if strings.TrimSpace(qallVersion) == "" {
		return ""
	}
	return fmt.Sprintf("==%s", strings.TrimSpace(qallVersion))
}

func shouldSkipDevPath(rel string) bool {
	name := filepath.Base(rel)
	switch name {
	case ".git", ".venv", "__pycache__", ".pytest_cache", ".mypy_cache", ".ruff_cache":
		return true
	}
	return strings.HasSuffix(name, ".pyc")
}

func hashDirContent(dir string) ([]byte, error) {
	h := sha256.New()
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "." {
			return err
		}

		if entry.IsDir() {
			if shouldSkipDevPath(rel) {
				return filepath.SkipDir
			}
			return nil
		}

		if !entry.Type().IsRegular() || shouldSkipDevPath(rel) {
			return nil
		}

		data, err := os.ReadFile(path)

		if err != nil {
			return err
		}

		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(data)
		h.Write([]byte{0})
		return nil
	})

	if err != nil {
		return nil, err
	}

	return h.Sum(nil), nil
}

func copyFilteredDir(srcDir, dstDir string) error {
	return filepath.WalkDir(srcDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(srcDir, path)

		if err != nil {
			return err
		}

		if entry.IsDir() {
			if rel != "." && shouldSkipDevPath(rel) {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dstDir, rel), 0755)
		}

		if !entry.Type().IsRegular() || shouldSkipDevPath(rel) {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}

		return os.WriteFile(filepath.Join(dstDir, rel), data, info.Mode().Perm())
	})
}

func validateSimpleToken(field, val string, allowEmpty bool) error {
	if val == "" {
		if allowEmpty {
			return nil
		}

		return fmt.Errorf("dockerfile generator: %s must not be empty", field)
	}

	for _, r := range val {
		if r <= 0x20 || r == 0x7f {
			return fmt.Errorf("dockerfile generator: %s %q must not contain whitespace or control characters", field, val)
		}
	}

	return nil
}

func shellQuoteSingle(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
