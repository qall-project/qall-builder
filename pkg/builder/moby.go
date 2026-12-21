package builder

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/client"

	"github.com/qall-project/qall-builder/pkg/object"
)

type MobyBackend struct {
	cli *client.Client
}

func NewMobyBackend() (*MobyBackend, error) {
	cli, err := client.New(client.FromEnv)

	if err != nil {
		return nil, fmt.Errorf("create docker builder client: %w", err)
	}

	return &MobyBackend{cli: cli}, nil
}

func (b *MobyBackend) Close() error {
	if b.cli != nil {
		return b.cli.Close()
	}

	return nil
}

// ImageExists implements core.ImageChecker so Builder skips already-built local tags.
func (b *MobyBackend) ImageExists(ctx context.Context, imageTag string) (bool, error) {
	_, err := b.cli.ImageInspect(ctx, imageTag)

	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}

		return false, err
	}

	return true, nil
}

func (b *MobyBackend) Build(
	ctx context.Context,
	req object.BuildRequest,
	imageTag string,
	contextDir string,
	dockerfilePath string,
) (object.BuildResult, error) {
	if req.OutputMode != "" && req.OutputMode != object.OutputModeLocal {
		return object.BuildResult{}, fmt.Errorf("docker backend only supports local output mode, got %q", req.OutputMode)
	}

	relDockerfile, err := filepath.Rel(contextDir, dockerfilePath)

	if err != nil {
		return object.BuildResult{}, fmt.Errorf("resolve relative dockerfile path: %w", err)
	}

	pr, pw := io.Pipe()

	go func() {
		pw.CloseWithError(writeDirTar(contextDir, pw))
	}()

	resp, err := b.cli.ImageBuild(ctx, pr, client.ImageBuildOptions{
		Tags:       []string{imageTag},
		Dockerfile: filepath.ToSlash(relDockerfile),
		Remove:     true,
		Version:    build.BuilderBuildKit,
		Labels: map[string]string{
			object.ManagedLabelKey: object.ManagedLabelValue,
		},
	})

	if err != nil {
		_ = pr.Close()
		return object.BuildResult{}, fmt.Errorf("docker image build (%s): %w", imageTag, err)
	}
	defer resp.Body.Close()

	out := io.Discard
	if req.LogWriter != nil {
		out = req.LogWriter
	}

	if err := jsonmessage.DisplayJSONMessagesStream(resp.Body, out, 0, false, nil); err != nil {
		return object.BuildResult{}, fmt.Errorf("docker build failed (%s): %w", imageTag, err)
	}

	return object.BuildResult{ImageTag: imageTag}, nil
}

func (b *MobyBackend) Prune(ctx context.Context, keepDuration time.Duration, keepBytes int64) (int64, error) {
	res, err := b.cli.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		ReservedSpace: keepBytes,
	})

	if err != nil {
		return 0, fmt.Errorf("docker build cache prune: %w", err)
	}

	return int64(res.Report.SpaceReclaimed), nil
}

func (b *MobyBackend) RemoveWorkflowRunVolumes(ctx context.Context, workflowRunID string, names []string) error {
	if len(names) == 0 || workflowRunID == "" {
		return nil
	}

	wanted := make(map[string]bool, len(names))
	for _, n := range names {
		if n != "" {
			wanted[n] = true
		}
	}

	if len(wanted) == 0 {
		return nil
	}

	opCtx, cancel := context.WithTimeout(ctx, dataloaderOpTimeout)
	defer cancel()

	filters := make(client.Filters).Add("label", object.DataloaderLabelWorkflowRunID+"="+workflowRunID)
	volumes, err := b.client.VolumeList(opCtx, client.VolumeListOptions{Filters: filters})

	if err != nil {
		return fmt.Errorf("list dataloader volumes of workflow run %s: %w", workflowRunID, err)
	}

	var errs []error

	for _, vol := range volumes.Items {
		if !wanted[vol.Labels[object.DataloaderLabelDataloader]] {
			continue
		}

		if err := b.removeDataloaderVolume(ctx, vol.Name); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func writeDirTar(rootDir string, w io.Writer) error {
	tw := tar.NewWriter(w)

	err := filepath.WalkDir(rootDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(rootDir, path)

		if err != nil || rel == "." || !entry.Type().IsRegular() {
			return err
		}

		info, err := entry.Info()

		if err != nil {
			return err
		}

		hdr := &tar.Header{
			Name:    filepath.ToSlash(rel),
			Mode:    int64(info.Mode().Perm()),
			Size:    info.Size(),
			ModTime: info.ModTime(),
		}

		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}

		f, err := os.Open(path)

		if err != nil {
			return err
		}
		defer f.Close()

		_, err = io.Copy(tw, f)
		return err
	})

	if err != nil {
		_ = tw.Close()
		return err
	}

	return tw.Close()
}
