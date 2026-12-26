package main

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestInstanceClaim_ReclaimDuringShutdown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses Unix control sockets")
	}
	claim := func(t *testing.T) *instanceClaim {
		t.Helper()
		socketPath, lockPath, err := instanceResourcePaths(serviceConfigDir(t), "work")
		if err != nil {
			t.Fatal(err)
		}
		c, err := claimInstanceName(socketPath, lockPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.handOver(); err != nil {
			t.Fatal(err)
		}
		return c
	}
	assertGone := func(t *testing.T, c *instanceClaim) {
		t.Helper()
		if conn, err := net.Dial("unix", c.socketPath); err == nil {
			conn.Close()
			t.Error("\nwanted:\nno listening socket\ngot:\none")
		}
		if _, err := os.Lstat(c.socketPath); !os.IsNotExist(err) {
			t.Errorf("\nwanted:\nno socket file\ngot:\nerror %v", err)
		}
	}

	t.Run("should not leave a listener when the listener closed before the name was taken back", func(t *testing.T) {
		c := claim(t)
		if err := c.listener.Close(); err != nil {
			t.Fatal(err)
		}
		if err := c.reclaim(); err != nil {
			t.Fatal(err)
		}
		if c.listener.current != nil {
			t.Error("\nwanted:\nno current listener\ngot:\none")
		}
		if err := c.release(); err != nil {
			t.Fatal(err)
		}
		assertGone(t, c)
	})

	t.Run("should not take the name back once it was released", func(t *testing.T) {
		c := claim(t)
		if err := c.release(); err != nil {
			t.Fatal(err)
		}
		if err := c.reclaim(); err != nil {
			t.Fatal(err)
		}
		assertGone(t, c)
	})
}

func TestReadProtoFiles_LinkedDirectory(t *testing.T) {
	t.Run("should read the files of a directory given by a link", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "real"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "real", "echo.proto"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"link", "api.proto"} {
			link := filepath.Join(dir, name)
			if err := os.Symlink(filepath.Join(dir, "real"), link); err != nil {
				t.Skipf("creating a link: %v", err)
			}
			files, err := readProtoFiles([]string{link})
			if err != nil || len(files) != 1 || files[0].Path != "echo.proto" || files[0].Content != "x" {
				t.Errorf("%s\nwanted:\necho.proto\ngot:\n%v, error %v", name, files, err)
			}
		}
	})
}
