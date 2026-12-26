package grpcclient

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/tfkr-ae/marasi/internal/conformance"
)

// InteropVersion is the io.grpc:grpc-interop-testing version (Apache-2.0)
// the image holds: grpc-java's interop server, and its interop client for
// the compressed cases.
const InteropVersion = "1.85.1"

// InteropImage is the tag of the image built from Dockerfile at
// InteropVersion.
var InteropImage = conformance.ImageTag("marasi-conformance-grpc-java", InteropVersion, dockerfile)

// GoInterop is grpc-go's interop client (Apache-2.0), which the harness
// installs with go install so it never enters go.mod.
const GoInterop = "google.golang.org/grpc/interop/client@v1.85.0"

//go:embed Dockerfile
var dockerfile []byte

// BuildImage builds InteropImage unless Docker already has it and returns
// its tag.
func (Suite) BuildImage(ctx context.Context, log io.Writer) (string, error) {
	return InteropImage, conformance.BuildImage(ctx, InteropImage, "VERSION="+InteropVersion, dockerfile, log)
}

// javaMain is the package of grpc-java's interop server and client.
const javaMain = "io.grpc.testing.integration."

// server is grpc-java's interop server in a container on the host's
// network.
type server struct{ name string }

// startServer starts grpc-java's interop server on port of every address,
// serving TLS with a certificate the harness CA issued for TargetHost. The
// server loads its certificate as the classpath resource certs/server1.pem,
// so the harness's goes in a directory ahead of the jars.
func startServer(ctx context.Context, name, port string, ca *conformance.CA) (*server, error) {
	if ca == nil {
		return nil, fmt.Errorf("the interop server needs the harness CA")
	}
	dir, err := os.MkdirTemp("", "conformance-grpc-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	cert, key, err := ca.Issue(TargetHost)
	if err != nil {
		return nil, err
	}
	certs := filepath.Join(dir, "certs")
	if err := os.Mkdir(certs, 0o755); err != nil {
		return nil, err
	}
	for file, data := range map[string][]byte{"server1.pem": cert, "server1.key": key} {
		if err := os.WriteFile(filepath.Join(certs, file), data, 0o644); err != nil {
			return nil, err
		}
	}
	conformance.RemoveContainer(name)
	if err := conformance.Docker(ctx, "create", "--name", name, "--network", "host", InteropImage,
		"java", "-cp", "/override:/interop/lib/*", javaMain+"TestServiceServer", "--port="+port, "--use_tls=true"); err != nil {
		return nil, err
	}
	s := &server{name: name}
	if err := conformance.Docker(ctx, "cp", dir, name+":/override"); err != nil {
		s.stop("")
		return nil, err
	}
	if err := conformance.Docker(ctx, "start", name); err != nil {
		s.stop("")
		return nil, err
	}
	if err := conformance.AwaitListener(ctx, "127.0.0.1:"+port); err != nil {
		logs, _ := exec.Command("docker", "logs", name).CombinedOutput()
		s.stop("")
		return nil, fmt.Errorf("starting the interop server: %w\n%s", err, logs)
	}
	return s, nil
}

// stop writes the server's log to logFile, unless it is empty, and
// removes the container.
func (s *server) stop(logFile string) {
	conformance.StopContainer(s.name, logFile)
}
