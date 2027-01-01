package marasi

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/armory"
	"github.com/tfkr-ae/marasi/domain"
)

var _ ArmoryService = (*armory.Manager)(nil)

// loadConfigDir returns a proxy whose marasi_config.yaml holds yaml.
func loadConfigDir(t *testing.T, yaml string) (*Proxy, error) {
	t.Helper()
	configDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(configDir, "marasi_config.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	return New(WithConfigDir(configDir))
}

func TestWithLogger(t *testing.T) {
	t.Parallel()

	t.Run("handles nil logger safely", func(t *testing.T) {
		p, err := New(
			WithLogger(nil),
		)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		if p.Logger == nil {
			t.Fatalf("\nwanted:\nnon-nil logger\ngot:\nnil")
		}

		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("\nwanted:\nno panic\ngot:\n%v", r)
			}
		}()

		p.Logger.Info("safe check")
	})
}

func TestWithWordlistManager(t *testing.T) {
	t.Parallel()

	t.Run("should raise an error if wordlist manager is nil", func(t *testing.T) {
		_, err := New(WithWordlistManager(nil))
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
	})
}

func TestWithConfigDir_WebSocketMaxMessageSize(t *testing.T) {
	t.Parallel()

	t.Run("should reject a negative limit", func(t *testing.T) {
		if _, err := loadConfigDir(t, "websocket_max_message_size: -1\n"); err == nil || !strings.Contains(err.Error(), "websocket_max_message_size") {
			t.Fatalf("\nwanted:\nan error naming websocket_max_message_size\ngot:\n%v", err)
		}
	})

	for _, yaml := range []string{"websocket_max_message_size: 0\n", "websocket_max_message_size: 1024\n"} {
		t.Run("should accept "+strings.TrimSpace(yaml), func(t *testing.T) {
			if _, err := loadConfigDir(t, yaml); err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
		})
	}
}

func TestWithConfigDir_StreamMaxMessageSize(t *testing.T) {
	t.Parallel()

	t.Run("should reject a negative limit", func(t *testing.T) {
		if _, err := loadConfigDir(t, "stream_max_message_size: -1\n"); err == nil || !strings.Contains(err.Error(), "stream_max_message_size") {
			t.Fatalf("\nwanted:\nan error naming stream_max_message_size\ngot:\n%v", err)
		}
	})

	t.Run("should read the limit in bytes", func(t *testing.T) {
		proxy, err := loadConfigDir(t, "stream_max_message_size: 1024\n")
		if err != nil || proxy.Config.StreamMaxMessageSize != 1024 {
			t.Fatalf("\nwanted:\n1024\ngot:\n%v, %v", proxy, err)
		}
	})
}

func TestWithConfigDir_BodyThreshold(t *testing.T) {
	t.Parallel()

	t.Run("should reject a negative threshold", func(t *testing.T) {
		if _, err := loadConfigDir(t, "body_threshold: -1\n"); err == nil || !strings.Contains(err.Error(), "body_threshold") {
			t.Fatalf("\nwanted:\nan error naming body_threshold\ngot:\n%v", err)
		}
	})

	tests := []struct {
		yaml string
		want int64
	}{
		{"", 64 << 20},
		{"body_threshold: 0\n", 64 << 20},
		{"body_threshold: 1024\n", 1024},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("should use %d bytes for %q", tt.want, tt.yaml), func(t *testing.T) {
			proxy, err := loadConfigDir(t, tt.yaml)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			if got := proxy.bodyThreshold(); got != tt.want {
				t.Fatalf("\nwanted:\n%d\ngot:\n%d", tt.want, got)
			}
		})
	}
}

func TestWithConfigDir_Updates(t *testing.T) {
	t.Parallel()

	t.Run("should reject an unknown channel", func(t *testing.T) {
		if _, err := loadConfigDir(t, "updates:\n  channel: beta\n"); err == nil || !strings.Contains(err.Error(), "updates.channel") {
			t.Fatalf("\nwanted:\nan error naming updates.channel\ngot:\n%v", err)
		}
	})

	for yaml, want := range map[string]UpdatesConfig{
		"":                                {},
		"updates:\n  channel: nightly\n":  {Channel: "nightly"},
		"updates:\n  auto_check: false\n": {AutoCheck: new(bool)},
		"updates:\n  channel: release\n":  {Channel: "release"},
	} {
		t.Run("should load "+strings.ReplaceAll(strings.TrimSpace(yaml), "\n", " "), func(t *testing.T) {
			proxy, err := loadConfigDir(t, yaml)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			got := proxy.Config.Updates
			if got.Channel != want.Channel || got.AutoCheckEnabled() != want.AutoCheckEnabled() {
				t.Fatalf("\nwanted:\nchannel %q auto check %v\ngot:\nchannel %q auto check %v", want.Channel, want.AutoCheckEnabled(), got.Channel, got.AutoCheckEnabled())
			}
		})
	}
}

func TestWithConfigDir_Documents(t *testing.T) {
	t.Parallel()

	defaultLimits := domain.DocumentLimits{
		MaxBodyBytes:        5 << 20,
		MaxAttachmentBytes:  20 << 20,
		ExtensionQuotaBytes: 50 << 20,
		ExtensionMaxCount:   1000,
		ClientQuotaBytes:    0,
	}

	t.Run("should use defaults when omitted or zero", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			yaml string
		}{
			{name: "omitted", yaml: ""},
			{
				name: "all zero",
				yaml: "documents:\n  max_body_bytes: 0\n  max_attachment_bytes: 0\n  rig_quota_bytes: 0\n  rig_max_count: 0\n  client_quota_bytes: 0\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				proxy, err := loadConfigDir(t, tc.yaml)
				if err != nil {
					t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
				}
				if got := proxy.DocumentLimits(); got != defaultLimits {
					t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", defaultLimits, got)
				}

				loaded, err := ReadConfig(proxy.ConfigDir)
				if err != nil {
					t.Fatalf("\nwanted:\nnil from ReadConfig\ngot:\n%v", err)
				}
				if got := loaded.Documents.Effective(); got != defaultLimits {
					t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", defaultLimits, got)
				}
			})
		}
	})

	t.Run("should use defaults when proxy config is nil", func(t *testing.T) {
		var nilProxy *Proxy
		if got := nilProxy.DocumentLimits(); got != defaultLimits {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", defaultLimits, got)
		}
		if got := (&Proxy{}).DocumentLimits(); got != defaultLimits {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", defaultLimits, got)
		}
	})

	t.Run("should apply positive overrides", func(t *testing.T) {
		yaml := strings.Join([]string{
			"documents:",
			"  max_body_bytes: 10485760",
			"  max_attachment_bytes: 31457280",
			"  rig_quota_bytes: 104857600",
			"  rig_max_count: 250",
			"  client_quota_bytes: 524288000",
			"",
		}, "\n")
		want := domain.DocumentLimits{
			MaxBodyBytes:        10 << 20,
			MaxAttachmentBytes:  30 << 20,
			ExtensionQuotaBytes: 100 << 20,
			ExtensionMaxCount:   250,
			ClientQuotaBytes:    500 << 20,
		}

		proxy, err := loadConfigDir(t, yaml)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if got := proxy.DocumentLimits(); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}

		loaded, err := ReadConfig(proxy.ConfigDir)
		if err != nil {
			t.Fatalf("\nwanted:\nnil from ReadConfig\ngot:\n%v", err)
		}
		if got := loaded.Documents.Effective(); got != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, got)
		}
	})

	t.Run("should reject negative values naming the field", func(t *testing.T) {
		fields := []string{
			"max_body_bytes",
			"max_attachment_bytes",
			"rig_quota_bytes",
			"rig_max_count",
			"client_quota_bytes",
		}
		for _, field := range fields {
			t.Run(field, func(t *testing.T) {
				yaml := fmt.Sprintf("documents:\n  %s: -1\n", field)
				wantField := "documents." + field

				if _, err := loadConfigDir(t, yaml); err == nil || !strings.Contains(err.Error(), wantField) {
					t.Fatalf("\nwanted:\nan error naming %s\ngot:\n%v", wantField, err)
				}

				configDir := t.TempDir()
				if err := os.WriteFile(filepath.Join(configDir, "marasi_config.yaml"), []byte(yaml), 0o600); err != nil {
					t.Fatalf("writing config: %v", err)
				}
				if _, err := ReadConfig(configDir); err == nil || !strings.Contains(err.Error(), wantField) {
					t.Fatalf("\nwanted:\nan error naming %s from ReadConfig\ngot:\n%v", wantField, err)
				}
			})
		}
	})
}

func TestConfigFilePermissions(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("file modes are POSIX")
	}
	const withCredentials = "upstream_proxies:\n  - name: corp\n    url: http://alice:s3cret@127.0.0.1:8080\n"
	write := func(t *testing.T, yaml string, mode os.FileMode) string {
		t.Helper()
		configDir := t.TempDir()
		path := filepath.Join(configDir, "marasi_config.yaml")
		if err := os.WriteFile(path, []byte(yaml), mode); err != nil {
			t.Fatalf("writing config: %v", err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatalf("setting config mode: %v", err)
		}
		return configDir
	}
	fileMode := func(t *testing.T, path string) os.FileMode {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("reading permissions for %s: %v", path, err)
		}
		return info.Mode().Perm()
	}

	t.Run("should create marasi.db readable by its owner only without creating marasi_config.yaml", func(t *testing.T) {
		configDir := t.TempDir()
		if _, err := New(WithConfigDir(configDir)); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if got := fileMode(t, filepath.Join(configDir, "marasi.db")); got != 0600 {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", os.FileMode(0600), got)
		}
		if _, err := os.Stat(filepath.Join(configDir, "marasi_config.yaml")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nno marasi_config.yaml\ngot:\n%v", err)
		}
	})

	t.Run("should migrate a legacy config holding upstream proxy credentials into 0600 marasi.db and 0600 backup", func(t *testing.T) {
		configDir := write(t, withCredentials, 0644)
		proxy, err := New(WithConfigDir(configDir))
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(proxy.Config.UpstreamProxies) != 1 || proxy.Config.UpstreamProxies[0].Name != "corp" {
			t.Fatalf("\nwanted:\nmigrated corp upstream proxy\ngot:\n%+v", proxy.Config.UpstreamProxies)
		}
		if got := fileMode(t, filepath.Join(configDir, "marasi.db")); got != 0600 {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", os.FileMode(0600), got)
		}
		if got := fileMode(t, filepath.Join(configDir, "marasi_config.yaml.bak")); got != 0600 {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", os.FileMode(0600), got)
		}
		if _, err := os.Stat(filepath.Join(configDir, "marasi_config.yaml")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("\nwanted:\nlegacy marasi_config.yaml renamed to backup\ngot:\n%v", err)
		}
	})

	t.Run("should migrate a legacy config holding upstream proxy credentials when ReadConfig loads it", func(t *testing.T) {
		configDir := write(t, withCredentials, 0640)
		cfg, err := ReadConfig(configDir)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if len(cfg.UpstreamProxies) != 1 || cfg.UpstreamProxies[0].Name != "corp" {
			t.Fatalf("\nwanted:\nmigrated corp upstream proxy\ngot:\n%+v", cfg.UpstreamProxies)
		}
		if got := fileMode(t, filepath.Join(configDir, "marasi.db")); got != 0600 {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", os.FileMode(0600), got)
		}
		if got := fileMode(t, filepath.Join(configDir, "marasi_config.yaml.bak")); got != 0600 {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", os.FileMode(0600), got)
		}
	})
}

func TestWithTLS(t *testing.T) {
	t.Parallel()

	newProxy := func(t *testing.T, configDir string, option func(*Proxy) error) *Proxy {
		t.Helper()
		proxy, err := New(
			WithConfigDir(configDir),
			option,
		)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		return proxy
	}

	t.Run("should serialize concurrent first initialization", func(t *testing.T) {
		configDir := t.TempDir()
		if _, err := New(WithConfigDir(configDir)); err != nil {
			t.Fatalf("preparing config directory: %v", err)
		}
		lock, err := acquireCertificateLock(context.Background(), configDir)
		if err != nil {
			t.Fatalf("acquiring certificate lock: %v", err)
		}

		const proxyCount = 6
		commands := make([]*exec.Cmd, proxyCount)
		outputs := make([]bytes.Buffer, proxyCount)
		errorsOutput := make([]bytes.Buffer, proxyCount)
		for i := range proxyCount {
			command := exec.Command(os.Args[0], "-test.run=^TestWithTLSHelperProcess$")
			command.Env = append(os.Environ(), "MARASI_TLS_HELPER=1", "MARASI_TLS_CONFIG_DIR="+configDir)
			command.Stdout = &outputs[i]
			command.Stderr = &errorsOutput[i]
			commands[i] = command
			if err := command.Start(); err != nil {
				releaseCertificateLock(lock)
				t.Fatalf("starting proxy %d: %v", i, err)
			}
		}
		time.Sleep(50 * time.Millisecond)
		if err := releaseCertificateLock(lock); err != nil {
			t.Fatalf("releasing certificate lock: %v", err)
		}

		for i, command := range commands {
			if err := command.Wait(); err != nil {
				t.Fatalf("\nwanted proxy %d error:\nnil\ngot:\n%v\n%s", i, err, errorsOutput[i].String())
			}
			want, got := helperSPKIHash(t, outputs[0].String()), helperSPKIHash(t, outputs[i].String())
			if got != want {
				t.Fatalf("\nwanted proxy %d certificate:\n%s\ngot:\n%s", i, want, got)
			}
		}
	})

	t.Run("should stop waiting when context is canceled", func(t *testing.T) {
		configDir := t.TempDir()
		lock, err := acquireCertificateLock(context.Background(), configDir)
		if err != nil {
			t.Fatalf("acquiring certificate lock: %v", err)
		}
		t.Cleanup(func() { releaseCertificateLock(lock) })

		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := New(
				WithConfigDir(configDir),
				WithTLSContext(ctx),
			)
			result <- err
		}()
		time.Sleep(20 * time.Millisecond)
		cancel()

		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", context.Canceled, err)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for canceled TLS initialization")
		}
	})

	t.Run("should replace an incomplete pair", func(t *testing.T) {
		configDir := t.TempDir()
		keyPath := filepath.Join(configDir, keyFile)
		if err := os.WriteFile(keyPath, []byte("incomplete key"), 0600); err != nil {
			t.Fatalf("writing incomplete key: %v", err)
		}

		proxy := newProxy(t, configDir, WithTLS())
		loadedCert, _, err := loadCertAndKey(configDir)
		if err != nil {
			t.Fatalf("loading replacement pair: %v", err)
		}
		if !proxy.Cert.Equal(loadedCert) {
			t.Fatalf("\nwanted:\n%x\ngot:\n%x", proxy.Cert.Raw, loadedCert.Raw)
		}
	})

	t.Run("should leave an established invalid pair unchanged", func(t *testing.T) {
		configDir := t.TempDir()
		certPath := filepath.Join(configDir, certFile)
		keyPath := filepath.Join(configDir, keyFile)
		wantCert := []byte("invalid certificate")
		wantKey := []byte("invalid key")
		if err := os.WriteFile(certPath, wantCert, 0600); err != nil {
			t.Fatalf("writing invalid certificate: %v", err)
		}
		if err := os.WriteFile(keyPath, wantKey, 0600); err != nil {
			t.Fatalf("writing invalid key: %v", err)
		}

		_, err := New(
			WithConfigDir(configDir),
			WithTLS(),
		)
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		gotCert, readErr := os.ReadFile(certPath)
		if readErr != nil {
			t.Fatalf("reading certificate: %v", readErr)
		}
		gotKey, readErr := os.ReadFile(keyPath)
		if readErr != nil {
			t.Fatalf("reading key: %v", readErr)
		}
		if !bytes.Equal(gotCert, wantCert) || !bytes.Equal(gotKey, wantKey) {
			t.Fatalf("\nwanted:\n%q and %q\ngot:\n%q and %q", wantCert, wantKey, gotCert, gotKey)
		}
	})

	t.Run("should reject a mismatched pair without replacing it", func(t *testing.T) {
		configDir := t.TempDir()
		cert, _, err := newCertificateAuthority("first", "first", time.Hour)
		if err != nil {
			t.Fatalf("creating certificate: %v", err)
		}
		_, key, err := newCertificateAuthority("second", "second", time.Hour)
		if err != nil {
			t.Fatalf("creating key: %v", err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
		keyBytes, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("marshaling key: %v", err)
		}
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})
		certPath := filepath.Join(configDir, certFile)
		keyPath := filepath.Join(configDir, keyFile)
		if err := os.WriteFile(certPath, certPEM, 0600); err != nil {
			t.Fatalf("writing certificate: %v", err)
		}
		if err := os.WriteFile(keyPath, keyPEM, 0600); err != nil {
			t.Fatalf("writing key: %v", err)
		}

		_, err = New(
			WithConfigDir(configDir),
			WithTLS(),
		)
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		gotCert, _ := os.ReadFile(certPath)
		gotKey, _ := os.ReadFile(keyPath)
		if !bytes.Equal(gotCert, certPEM) || !bytes.Equal(gotKey, keyPEM) {
			t.Fatalf("mismatched pair was replaced")
		}
	})

	t.Run("should remove temporary files after publishing", func(t *testing.T) {
		configDir := t.TempDir()
		newProxy(t, configDir, WithTLS())

		matches, err := filepath.Glob(filepath.Join(configDir, ".marasi-*.tmp"))
		if err != nil {
			t.Fatalf("finding temporary files: %v", err)
		}
		if len(matches) != 0 {
			t.Fatalf("\nwanted:\nno temporary certificate files\ngot:\n%v", matches)
		}
		if _, err := os.Stat(filepath.Join(configDir, "certificate.lock")); err != nil {
			t.Fatalf("checking retained certificate lock: %v", err)
		}
	})

	t.Run("should remove temporary files after publishing fails", func(t *testing.T) {
		configDir := t.TempDir()
		keyPath := filepath.Join(configDir, keyFile)
		if err := os.Mkdir(keyPath, 0700); err != nil {
			t.Fatalf("creating obstructing key directory: %v", err)
		}
		if err := os.WriteFile(filepath.Join(keyPath, "keep"), []byte("keep"), 0600); err != nil {
			t.Fatalf("populating obstructing key directory: %v", err)
		}

		_, err := New(
			WithConfigDir(configDir),
			WithTLS(),
		)
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		matches, globErr := filepath.Glob(filepath.Join(configDir, ".marasi-*.tmp"))
		if globErr != nil {
			t.Fatalf("finding temporary files: %v", globErr)
		}
		if len(matches) != 0 {
			t.Fatalf("\nwanted:\nno temporary certificate files\ngot:\n%v", matches)
		}
	})
}

// helperSPKIPrefix starts the line the helper process prints its certificate
// hash on. The test binary prints lines of its own, which differ between
// processes under -cover.
const helperSPKIPrefix = "spki: "

// helperSPKIHash is the certificate hash in a helper process's output.
func helperSPKIHash(t *testing.T, output string) string {
	t.Helper()
	for line := range strings.Lines(output) {
		if hash, ok := strings.CutPrefix(line, helperSPKIPrefix); ok && strings.TrimSpace(hash) != "" {
			return strings.TrimSpace(hash)
		}
	}
	t.Fatalf("\nwanted:\na line starting %q\ngot:\n%s", helperSPKIPrefix, output)
	return ""
}

func TestWithTLSHelperProcess(t *testing.T) {
	t.Parallel()

	if os.Getenv("MARASI_TLS_HELPER") != "1" {
		return
	}
	proxy, err := New(
		WithConfigDir(os.Getenv("MARASI_TLS_CONFIG_DIR")),
		WithTLSContext(context.Background()),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Println(helperSPKIPrefix + proxy.SPKIHash); err != nil {
		t.Fatal(err)
	}
}

func TestWithArmory(t *testing.T) {
	t.Parallel()

	t.Run("should return an error if armory service is nil", func(t *testing.T) {
		_, err := New(WithArmory(nil))
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "armory service cannot be nil") {
			t.Fatalf("\nwanted:\nerror containing 'armory service cannot be nil'\ngot:\n%v", err)
		}
	})
}

func TestGetWordlistManager(t *testing.T) {
	t.Parallel()

	proxy := &Proxy{}

	_, err := proxy.GetWordlistManager()
	if !errors.Is(err, ErrWordlistManagerNotSet) {
		t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrWordlistManagerNotSet, err)
	}
}

func TestWithWebSocketOpenHandler(t *testing.T) {
	t.Parallel()

	proxy := &Proxy{}
	called := false
	handler := func(domain.WebSocketConnection) error {
		called = true
		return nil
	}

	err := WithWebSocketOpenHandler(handler)(proxy)
	if err != nil {
		t.Fatalf("wanted: nil\ngot: %v", err)
	}
	if proxy.OnWebSocketOpen == nil {
		t.Fatalf("wanted websocket open handler to be set")
	}
	if err := proxy.OnWebSocketOpen(domain.WebSocketConnection{}); err != nil {
		t.Fatalf("calling websocket open handler: %v", err)
	}
	if !called {
		t.Fatalf("wanted websocket open handler to be called")
	}
	if err := WithWebSocketOpenHandler(handler)(proxy); err == nil {
		t.Fatalf("wanted duplicate websocket open handler error")
	}
}

func TestWithWebSocketMessageHandler(t *testing.T) {
	t.Parallel()

	proxy := &Proxy{}
	called := false
	handler := func(domain.WebSocketMessage) error {
		called = true
		return nil
	}

	err := WithWebSocketMessageHandler(handler)(proxy)
	if err != nil {
		t.Fatalf("wanted: nil\ngot: %v", err)
	}
	if proxy.OnWebSocketMessage == nil {
		t.Fatalf("wanted websocket message handler to be set")
	}
	if err := proxy.OnWebSocketMessage(domain.WebSocketMessage{}); err != nil {
		t.Fatalf("calling websocket message handler: %v", err)
	}
	if !called {
		t.Fatalf("wanted websocket message handler to be called")
	}
	if err := WithWebSocketMessageHandler(handler)(proxy); err == nil {
		t.Fatalf("wanted duplicate websocket message handler error")
	}
}

func TestWithWebSocketCloseHandler(t *testing.T) {
	t.Parallel()

	proxy := &Proxy{}
	called := false
	handler := func(domain.WebSocketConnection) error {
		called = true
		return nil
	}

	err := WithWebSocketCloseHandler(handler)(proxy)
	if err != nil {
		t.Fatalf("wanted: nil\ngot: %v", err)
	}
	if proxy.OnWebSocketClose == nil {
		t.Fatalf("wanted websocket close handler to be set")
	}
	if err := proxy.OnWebSocketClose(domain.WebSocketConnection{}); err != nil {
		t.Fatalf("calling websocket close handler: %v", err)
	}
	if !called {
		t.Fatalf("wanted websocket close handler to be called")
	}
	if err := WithWebSocketCloseHandler(handler)(proxy); err == nil {
		t.Fatalf("wanted duplicate websocket close handler error")
	}
}

func TestWithWebSocketInterceptHandler(t *testing.T) {
	t.Parallel()

	proxy := &Proxy{}
	called := false
	handler := func(domain.WebSocketMessage) error {
		called = true
		return nil
	}

	err := WithWebSocketInterceptHandler(handler)(proxy)
	if err != nil {
		t.Fatalf("wanted: nil\ngot: %v", err)
	}
	if proxy.OnWebSocketIntercept == nil {
		t.Fatalf("wanted websocket intercept handler to be set")
	}
	if err := proxy.OnWebSocketIntercept(domain.WebSocketMessage{}); err != nil {
		t.Fatalf("calling websocket intercept handler: %v", err)
	}
	if !called {
		t.Fatalf("wanted websocket intercept handler to be called")
	}
	if err := WithWebSocketInterceptHandler(handler)(proxy); err == nil {
		t.Fatalf("wanted duplicate websocket intercept handler error")
	}
}

type failingWaypointRepository struct {
	domain.WaypointRepository
}

func (failingWaypointRepository) GetWaypoints() ([]*domain.Waypoint, error) {
	return nil, errors.New("disk I/O error")
}

func (failingWaypointRepository) GetWaypointText() (string, error) {
	return "", errors.New("disk I/O error")
}

func TestWithWaypointRepository(t *testing.T) {
	t.Parallel()

	t.Run("should return the error of waypoints it cannot read", func(t *testing.T) {
		_, err := New(WithWaypointRepository(failingWaypointRepository{}))
		if err == nil || !strings.Contains(err.Error(), "syncing waypoints: disk I/O error") {
			t.Fatalf("\nwanted:\nsyncing waypoints: disk I/O error\ngot:\n%v", err)
		}
	})

	t.Run("should accept no repository", func(t *testing.T) {
		if _, err := New(WithWaypointRepository(nil)); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
	})
}

func TestWithExtensions(t *testing.T) {
	t.Parallel()

	t.Run("should return the error of an extension it cannot prepare", func(t *testing.T) {
		pkgID := "tfkr/broken"
		badHooks := "this is not lua"
		manifest := `{"id":"tfkr/broken","name":"broken","version":"1.0.0","permissions":["hooks:read"]}`
		_, err := New(
			WithConfigDir(t.TempDir()),
			WithExtensions([]*domain.Extension{{
				Name:         "broken",
				PackageID:    &pkgID,
				ManifestJSON: &manifest,
				HooksLua:     &badHooks,
				Enabled:      true,
			}}),
		)
		if err == nil || !strings.Contains(err.Error(), "preparing extension broken") {
			t.Fatalf("\nwanted:\npreparing extension broken\ngot:\n%v", err)
		}
	})
}
