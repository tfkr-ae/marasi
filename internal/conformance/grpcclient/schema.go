package grpcclient

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/tfkr-ae/marasi/internal/conformance"
)

// protoDir is where the interop jar keeps its .proto files.
const protoDir = "grpc/testing/"

// ProtoSchema reads the interop messages' .proto files, grpc/testing/*.proto,
// from grpc-java's grpc-interop-testing jar in InteropImage: the
// definitions the interop server is built from, which grpc-go's interop
// client shares. The checkpoint-edit-named run adds them as the project's
// protobuf schema.
func ProtoSchema(ctx context.Context, log io.Writer) ([]conformance.ProtoFile, error) {
	if log == nil {
		log = io.Discard
	}
	if err := buildImage(ctx, log); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "conformance-grpc-proto-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	container := fmt.Sprintf("marasi-conformance-%d-%s-proto", os.Getpid(), Name)
	_ = exec.Command("docker", "rm", "--force", container).Run()
	if out, err := exec.CommandContext(ctx, "docker", "create", "--name", container, InteropImage).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("creating a container of %s: %w: %s", InteropImage, err, strings.TrimSpace(string(out)))
	}
	defer func() { _ = exec.Command("docker", "rm", "--force", container).Run() }()
	jar := filepath.Join(dir, "interop.jar")
	source := container + ":/interop/lib/grpc-interop-testing-" + InteropVersion + ".jar"
	if out, err := exec.CommandContext(ctx, "docker", "cp", source, jar).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("copying the interop jar out of %s: %w: %s", InteropImage, err, strings.TrimSpace(string(out)))
	}
	return jarProtos(jar)
}

// jarProtos reads the .proto files under protoDir in the jar at file, by
// their path in the jar, which is the path their imports name.
func jarProtos(file string) ([]conformance.ProtoFile, error) {
	jar, err := zip.OpenReader(file)
	if err != nil {
		return nil, err
	}
	defer jar.Close()
	var files []conformance.ProtoFile
	for _, entry := range jar.File {
		if !strings.HasPrefix(entry.Name, protoDir) || path.Ext(entry.Name) != ".proto" {
			continue
		}
		r, err := entry.Open()
		if err != nil {
			return nil, err
		}
		content, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			return nil, err
		}
		files = append(files, conformance.ProtoFile{Path: entry.Name, Content: string(content)})
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("the interop jar has no %s*.proto files", protoDir)
	}
	return files, nil
}
