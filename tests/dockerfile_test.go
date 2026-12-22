package tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qall-project/qall-builder/pkg/dockerfile"
	dataobject "github.com/qall-project/qall-data/go/pkg/object"
)

func TestGenerator_StandardPayload(t *testing.T) {
	gen := dockerfile.NewGenerator()

	rendered, err := gen.Render(dataobject.Payload{
		Type:               "task_payload",
		CodeFormat:         "qall v1",
		Image:              "python:3.12-slim",
		RuntimeQallVersion: "0.4.2",
		Requirements:       []string{"numpy==2.1.0\nscipy", "qiskit"},
	}, false)
	if err != nil {
		t.Fatalf("unexpected render error: %v", err)
	}

	required := []string{
		"FROM python:3.12-slim",
		`LABEL org.qall.managed="true"`,
		"WORKDIR /qall-workspace",
		"RUN uv python install 3.13",
		"RUN uv tool install 'qall==0.4.2' --python 3.13 --with 'numpy==2.1.0' --with 'scipy' --with 'qiskit'",
	}
	for _, snippet := range required {
		if !strings.Contains(rendered, snippet) {
			t.Errorf("expected snippet %q in Dockerfile:\n%s", snippet, rendered)
		}
	}

	if strings.Contains(rendered, "ENTRYPOINT") {
		t.Errorf("Dockerfile must not define ENTRYPOINT (managed at runtime by qall-daemon):\n%s", rendered)
	}
}

func TestGenerator_DefaultBaseImageAndNoVersionPin(t *testing.T) {
	gen := dockerfile.NewGenerator()

	rendered, err := gen.Render(dataobject.Payload{}, false)
	if err != nil {
		t.Fatalf("unexpected render error: %v", err)
	}

	if !strings.Contains(rendered, "FROM "+dockerfile.DefaultBaseImage) {
		t.Errorf("expected default base image %s, got:\n%s", dockerfile.DefaultBaseImage, rendered)
	}

	if !strings.Contains(rendered, "RUN uv tool install qall --python 3.13") {
		t.Errorf("expected unpinned qall install, got:\n%s", rendered)
	}

	if strings.Contains(rendered, "libgl1") {
		t.Errorf("did not expect extra system libs when requirements list is empty:\n%s", rendered)
	}

	if !strings.Contains(rendered, "RUN uv tool install 'qall' --python 3.13") {
		t.Errorf("expected unpinned qall install, got:\n%s", rendered)
	}
}

func TestGenerator_RawDockerfileOverride(t *testing.T) {
	gen := dockerfile.NewGenerator()

	raw := "FROM nvidia/cuda:12.4.1-runtime-ubuntu22.04\nRUN pip install torch==2.4.0\n"
	rendered, err := gen.Render(dataobject.Payload{
		Image:              "ignored-base:latest",
		RuntimeQallVersion: "9.9.9",
		Requirements:       []string{"ignored-package"},
		Dockerfile:         raw,
	}, false)
	if err != nil {
		t.Fatalf("unexpected render error: %v", err)
	}

	if strings.Contains(rendered, "ignored") {
		t.Errorf("raw Dockerfile must ignore Image, Requirements, and RuntimeQallVersion:\n%s", rendered)
	}
	if !strings.Contains(rendered, "FROM nvidia/cuda:12.4.1-runtime-ubuntu22.04") {
		t.Errorf("raw Dockerfile content missing:\n%s", rendered)
	}
	if !strings.Contains(rendered, `LABEL org.qall.managed="true"`) {
		t.Errorf("expected managed label appended to raw Dockerfile:\n%s", rendered)
	}
}

func TestGenerator_PrepareContextWithLocalDevSDK(t *testing.T) {
	gen := dockerfile.NewGenerator()

	devDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(devDir, "pyproject.toml"), []byte("[project]\nname='qall'"), 0644); err != nil {
		t.Fatal(err)
	}
	// Noise files that must be excluded from the build context
	if err := os.MkdirAll(filepath.Join(devDir, "__pycache__"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(devDir, "__pycache__", "mod.pyc"), []byte("bytecode"), 0644); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	dfPath, err := gen.PrepareContext(workDir, dataobject.Payload{Image: "python:3.11-slim"}, devDir)
	if err != nil {
		t.Fatalf("PrepareContext failed: %v", err)
	}

	dfBytes, err := os.ReadFile(dfPath)
	if err != nil {
		t.Fatalf("failed to read generated Dockerfile: %v", err)
	}
	if !strings.Contains(string(dfBytes), "COPY qall /qall-workspace/qall") {
		t.Errorf("expected local SDK COPY instruction in Dockerfile:\n%s", string(dfBytes))
	}

	if _, err := os.Stat(filepath.Join(workDir, "qall", "pyproject.toml")); err != nil {
		t.Errorf("expected pyproject.toml copied into build context: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "qall", "__pycache__")); !os.IsNotExist(err) {
		t.Errorf("expected __pycache__ to be excluded from build context")
	}
}

func TestGenerator_ComputeImageTagDeterminismAndDevFingerprint(t *testing.T) {
	gen := dockerfile.NewGenerator()

	p1 := dataobject.Payload{
		Image:              "python:3.11-slim",
		RuntimeQallVersion: "0.4.0",
		Requirements:       []string{"numpy", "scipy"},
	}
	p2 := dataobject.Payload{
		Image:              "python:3.11-slim",
		RuntimeQallVersion: "0.4.0",
		Requirements:       []string{"numpy", "qiskit"},
	}

	tag1, err := gen.ComputeImageTag("qall-task", p1, "")
	if err != nil {
		t.Fatal(err)
	}
	tag1Repeat, err := gen.ComputeImageTag("qall-task", p1, "")
	if err != nil {
		t.Fatal(err)
	}
	tag2, err := gen.ComputeImageTag("qall-task", p2, "")
	if err != nil {
		t.Fatal(err)
	}

	if tag1 != tag1Repeat {
		t.Fatalf("expected deterministic tag, got %q vs %q", tag1, tag1Repeat)
	}
	if tag1 == tag2 {
		t.Fatalf("expected distinct tags for different requirements, both got %q", tag1)
	}

	// Changing local dev SDK content must invalidate the computed image tag
	devDir := t.TempDir()
	sdkFile := filepath.Join(devDir, "sdk.py")
	if err := os.WriteFile(sdkFile, []byte("v1"), 0644); err != nil {
		t.Fatal(err)
	}
	tagDev1, err := gen.ComputeImageTag("qall-task", p1, devDir)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(sdkFile, []byte("v2"), 0644); err != nil {
		t.Fatal(err)
	}
	tagDev2, err := gen.ComputeImageTag("qall-task", p1, devDir)
	if err != nil {
		t.Fatal(err)
	}

	if tagDev1 == tagDev2 {
		t.Fatalf("expected dev dir modification to produce a new tag, both got %q", tagDev1)
	}
}
