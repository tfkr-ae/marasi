package h2client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestRunCase_Cancelled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in h2spec is a shell script")
	}
	t.Run("should return the cancellation when h2spec is killed", func(t *testing.T) {
		h2spec := filepath.Join(t.TempDir(), "h2spec")
		if err := os.WriteFile(h2spec, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if _, _, err := (Suite{}).runCase(ctx, h2spec, "1", Test{}, t.TempDir()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", context.DeadlineExceeded, err)
		}
	})
}
