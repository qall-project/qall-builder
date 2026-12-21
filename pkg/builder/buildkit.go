package builder

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/docker/cli/cli/config/types"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/auth/authprovider"
	"github.com/tonistiigi/fsutil"

	"github.com/qall-project/qall-builder/pkg/object"
)

type BuildKitBackend struct {
	bk *client.Client
}

// NewBackend connects to a local or remote buildkitd daemon
// (e.g. "unix:///run/buildkit/buildkitd.sock" or "tcp://127.0.0.1:1234").
func NewBuildKitBackend(ctx context.Context, addr string) (*BuildKitBackend, error) {
	if addr == "" {
		addr = "unix:///run/buildkit/buildkitd.sock"
	}

	bk, err := client.New(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("connect to buildkit (%s): %w", addr, err)
	}

	return &BuildKitBackend{bk: bk}, nil
}

func (b *BuildKitBackend) Close() error {
	if b.bk != nil {
		return b.bk.Close()
	}
	return nil
}

func (b *BuildKitBackend) Build(
	ctx context.Context,
	req object.BuildRequest,
	imageTag string,
	contextDir string,
	dockerfilePath string,
) (object.BuildResult, error) {
	contextFS, err := fsutil.NewFS(contextDir)
	if err != nil {
		return object.BuildResult{}, fmt.Errorf("open build context dir: %w", err)
	}

	dockerfileFS, err := fsutil.NewFS(filepath.Dir(dockerfilePath))
	if err != nil {
		return object.BuildResult{}, fmt.Errorf("open dockerfile dir: %w", err)
	}

	exportEntry, outFile, err := buildExportEntry(req, imageTag)
	if err != nil {
		return object.BuildResult{}, err
	}

	var succeeded bool
	if outFile != nil {
		defer func() {
			_ = outFile.Close()
			if !succeeded {
				_ = os.Remove(req.LocalOutputPath)
			}
		}()
	}

	var sessions []session.Attachable
	if req.RegistryAuth != nil && req.RegistryAuth.ServerAddress != "" {
		sessions = append(sessions, authprovider.NewDockerAuthProvider(authprovider.DockerAuthProviderConfig{
			AuthConfigProvider: staticAuthProvider(*req.RegistryAuth),
		}))
	}

	managedLabelAttr := fmt.Sprintf("label:%s", object.ManagedLabelKey)
	solveOpt := client.SolveOpt{
		Frontend: "dockerfile.v0",
		FrontendAttrs: map[string]string{
			"filename":       filepath.Base(dockerfilePath),
			managedLabelAttr: object.ManagedLabelValue,
		},
		LocalMounts: map[string]fsutil.FS{
			"context":    contextFS,
			"dockerfile": dockerfileFS,
		},
		Exports: []client.ExportEntry{exportEntry},
		Session: sessions,
	}

	statusCh := make(chan *client.SolveStatus)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for st := range statusCh {
			if req.LogWriter == nil {
				continue
			}
			for _, log := range st.Logs {
				_, _ = req.LogWriter.Write(log.Data)
			}
		}
	}()

	resp, err := b.bk.Solve(ctx, nil, solveOpt, statusCh)
	<-doneCh
	if err != nil {
		return object.BuildResult{}, fmt.Errorf("buildkit solve (%s): %w", imageTag, err)
	}

	return object.BuildResult{
		ImageTag:    imageTag,
		ImageDigest: resp.ExporterResponse["containerimage.digest"],
	}, nil
}

// Prune runs BuildKit's native LRU garbage collector filtered strictly to Qall-managed layers.
// Unrelated Docker builds and user images on the host are never touched.
func (b *BuildKitBackend) Prune(ctx context.Context, keepDuration time.Duration, keepBytes int64) (int64, error) {
	ch := make(chan client.UsageInfo)
	var reclaimed int64

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for info := range ch {
			reclaimed += info.Size
		}
	}()

	labelFilter := fmt.Sprintf("label==%s=%s", object.ManagedLabelKey, object.ManagedLabelValue)
	err := b.bk.Prune(
		ctx,
		ch,
		client.WithKeepOpt(keepDuration, keepBytes, 0, 0),
		client.WithFilter([]string{labelFilter}),
	)
	<-doneCh
	if err != nil {
		return reclaimed, fmt.Errorf("buildkit prune: %w", err)
	}
	return reclaimed, nil
}

func buildExportEntry(req object.BuildRequest, imageTag string) (client.ExportEntry, *os.File, error) {
	switch req.OutputMode {
	case object.OutputModeRegistry:
		return client.ExportEntry{
			Type: client.ExporterImage,
			Attrs: map[string]string{
				"name": imageTag,
				"push": "true",
			},
		}, nil, nil

	case object.OutputModeLocal, "":
		return client.ExportEntry{
			Type: client.ExporterDocker,
			Attrs: map[string]string{
				"name": imageTag,
			},
		}, nil, nil

	case object.OutputModeOCIArchive:
		if req.LocalOutputPath == "" {
			return client.ExportEntry{}, nil, fmt.Errorf("LocalOutputPath is required for oci_archive output mode")
		}
		f, err := os.Create(req.LocalOutputPath)
		if err != nil {
			return client.ExportEntry{}, nil, fmt.Errorf("create oci archive file: %w", err)
		}
		return client.ExportEntry{
			Type: client.ExporterOCI,
			Attrs: map[string]string{
				"name": imageTag,
			},
			Output: func(_ map[string]string) (io.WriteCloser, error) {
				return f, nil
			},
		}, f, nil

	default:
		return client.ExportEntry{}, nil, fmt.Errorf("unsupported output mode %q", req.OutputMode)
	}
}

func staticAuthProvider(auth object.ImageRegistryAuth) authprovider.AuthConfigProvider {
	targetHost := normalizeRegistryHost(auth.ServerAddress)

	return func(_ context.Context, host string, _ []string, _ authprovider.ExpireCachedAuthCheck) (types.AuthConfig, error) {
		if normalizeRegistryHost(host) == targetHost {
			return types.AuthConfig{
				Username: auth.Username,
				Password: auth.Password,
			}, nil
		}

		return types.AuthConfig{}, nil
	}
}

func normalizeRegistryHost(addr string) string {
	addr = strings.TrimSpace(addr)
	addr = strings.TrimPrefix(addr, "https://")
	addr = strings.TrimPrefix(addr, "http://")
	addr, _, _ = strings.Cut(addr, "/")
	return strings.ToLower(addr)
}
