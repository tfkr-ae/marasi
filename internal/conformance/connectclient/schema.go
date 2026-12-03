package connectclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/tfkr-ae/marasi/internal/conformance"
)

// protoDir is where Runner keeps the .proto files of its conformance
// service, relative to its proto directory, which is the root their
// imports resolve from.
const protoDir = "connectrpc/conformance/v1"

// ProtoSchema reads Runner's own .proto files, connectrpc/conformance/v1/*.proto,
// from the module at RunnerVersion: the definitions its reference client
// and servers are built from. go mod download fetches the module into the
// module cache without it entering go.mod. The checkpoint-edit-named run
// adds the files as the project's protobuf schema.
func ProtoSchema(ctx context.Context, log io.Writer) ([]conformance.ProtoFile, error) {
	cmd := exec.CommandContext(ctx, "go", "mod", "download", "-json", Runner+"@"+RunnerVersion)
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("downloading %s@%s with go mod download: %w: %s", Runner, RunnerVersion, err, strings.TrimSpace(stderr.String()))
	}
	var module struct{ Dir string }
	if err := json.Unmarshal(out, &module); err != nil || module.Dir == "" {
		return nil, fmt.Errorf("reading go mod download's answer %q: %w", out, err)
	}
	root := filepath.Join(module.Dir, "proto")
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(protoDir)))
	if err != nil {
		return nil, err
	}
	var files []conformance.ProtoFile
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".proto" {
			continue
		}
		name := path.Join(protoDir, entry.Name())
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil {
			return nil, err
		}
		files = append(files, conformance.ProtoFile{Path: name, Content: string(content)})
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s@%s has no %s/*.proto files", Runner, RunnerVersion, protoDir)
	}
	return files, nil
}
