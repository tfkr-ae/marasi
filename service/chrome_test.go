package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi"
	marasichrome "github.com/tfkr-ae/marasi/chrome"
	"github.com/tfkr-ae/marasi/internal/filelock"
)

func newChromeTestProxy(t *testing.T, configDir string) *marasi.Proxy {
	t.Helper()
	proxy, err := marasi.New(marasi.WithConfigDir(configDir))
	if err != nil {
		t.Fatalf("creating test proxy: %v", err)
	}
	return proxy
}

func TestChromeProfiles(t *testing.T) {
	t.Parallel()

	t.Run("should register a profile without creating its directory", func(t *testing.T) {
		configDir := t.TempDir()
		proxy := newChromeTestProxy(t, configDir)
		chrome := NewChrome(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)

		profiles, err := chrome.AddProfile(context.Background(), " pentest ")
		if err != nil {
			t.Fatalf("adding profile: %v", err)
		}
		if len(profiles) != 1 || profiles[0] != "pentest" {
			t.Fatalf("\nwanted:\n[pentest]\ngot:\n%v", profiles)
		}
		if _, err := os.Stat(filepath.Join(configDir, "chrome_profiles", "pentest")); !os.IsNotExist(err) {
			t.Fatalf("\nwanted:\nprofile directory not to exist\ngot:\n%v", err)
		}
	})

	t.Run("should delete a registered profile directory", func(t *testing.T) {
		configDir := t.TempDir()
		proxy := newChromeTestProxy(t, configDir)
		module := NewChrome(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		remover := NewChrome(newChromeTestProxy(t, configDir), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		if _, err := module.AddProfile(context.Background(), "pentest"); err != nil {
			t.Fatalf("adding profile: %v", err)
		}
		profileDir := filepath.Join(configDir, "chrome_profiles", "pentest")
		if err := os.MkdirAll(profileDir, 0700); err != nil {
			t.Fatalf("creating profile directory: %v", err)
		}
		if err := os.WriteFile(filepath.Join(profileDir, "Preferences"), []byte("{}"), 0600); err != nil {
			t.Fatalf("writing profile file: %v", err)
		}

		profiles, err := remover.RemoveProfile(context.Background(), "pentest")
		if err != nil {
			t.Fatalf("removing profile: %v", err)
		}
		if len(profiles) != 0 {
			t.Fatalf("\nwanted:\nno profiles\ngot:\n%v", profiles)
		}
		if _, err := os.Stat(profileDir); !os.IsNotExist(err) {
			t.Fatalf("\nwanted:\nprofile directory removed\ngot:\n%v", err)
		}
	})

	t.Run("should reject duplicate and missing profiles", func(t *testing.T) {
		module := NewChrome(newChromeTestProxy(t, t.TempDir()), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		if _, err := module.AddProfile(context.Background(), "pentest"); err != nil {
			t.Fatalf("adding profile: %v", err)
		}
		if _, err := module.AddProfile(context.Background(), "pentest"); !errors.Is(err, ErrChromeProfileAlreadyExists) {
			t.Fatalf("\nwanted:\nprofile already exists\ngot:\n%v", err)
		}
		if _, err := module.RemoveProfile(context.Background(), "missing"); !errors.Is(err, ErrChromeNotFound) {
			t.Fatalf("\nwanted:\nprofile not found\ngot:\n%v", err)
		}
	})

	t.Run("should keep a profile registered when its directory cannot be removed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("uses Unix directory permissions")
		}
		configDir := t.TempDir()
		proxy := newChromeTestProxy(t, configDir)
		module := NewChrome(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		if _, err := module.AddProfile(context.Background(), "pentest"); err != nil {
			t.Fatalf("adding profile: %v", err)
		}
		profilesDir := filepath.Join(configDir, "chrome_profiles")
		profileDir := filepath.Join(profilesDir, "pentest")
		if err := os.MkdirAll(profileDir, 0700); err != nil {
			t.Fatalf("creating profile directory: %v", err)
		}
		if err := os.Chmod(profilesDir, 0500); err != nil {
			t.Fatalf("making profile directory read-only: %v", err)
		}
		defer os.Chmod(profilesDir, 0700)

		if _, err := module.RemoveProfile(context.Background(), "pentest"); err == nil {
			t.Fatal("\nwanted:\nprofile removal error\ngot:\nnil")
		}
		profiles, err := module.Profiles(context.Background())
		if err != nil || len(profiles) != 1 || profiles[0] != "pentest" {
			t.Fatalf("\nwanted:\n[pentest]\ngot:\n%v, %v", profiles, err)
		}
	})

	t.Run("should refuse to add or start a name that is not its own directory", func(t *testing.T) {
		module := NewChrome(newChromeTestProxy(t, t.TempDir()), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		names := []string{".", " . ", "..", "a/b"}
		if runtime.GOOS == "windows" {
			names = append(names, "...", ". .", "pentest.", "pentest::$INDEX_ALLOCATION")
		}
		for _, name := range names {
			if _, err := module.AddProfile(context.Background(), name); !errors.Is(err, ErrInvalidChromeRequest) {
				t.Errorf("adding %q: wanted invalid chrome request, got %v", name, err)
			}
			if err := module.proxy.Config.AddChromeProfile(name); err == nil {
				t.Errorf("adding %q to the config: wanted an error, got nil", name)
			}
			if _, err := module.Start(context.Background(), name, ChromeStartOptions{}); !errors.Is(err, ErrInvalidChromeRequest) {
				t.Errorf("starting %q: wanted invalid chrome request, got %v", name, err)
			}
			if _, err := module.RemoveProfile(context.Background(), name); !errors.Is(err, ErrInvalidChromeRequest) {
				t.Errorf("removing unlisted %q: wanted invalid chrome request, got %v", name, err)
			}
		}
	})

	t.Run("should unregister a listed invalid name without deleting anything", func(t *testing.T) {
		configDir := t.TempDir()
		module := NewChrome(newChromeTestProxy(t, configDir), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		names := []string{".", "..", "pentest/Default", " pentest ", "...", "pentest.", "pentest::$INDEX_ALLOCATION"}
		config := "chrome_profiles:\n    - pentest\n"
		for _, name := range names {
			config += fmt.Sprintf("    - %q\n", name)
		}
		if err := os.WriteFile(filepath.Join(configDir, "marasi_config.yaml"), []byte(config), 0600); err != nil {
			t.Fatalf("writing config: %v", err)
		}
		profileData := filepath.Join(configDir, "chrome_profiles", "pentest", "Default")
		if err := os.MkdirAll(profileData, 0700); err != nil {
			t.Fatalf("creating profile directory: %v", err)
		}

		for i, name := range names {
			profiles, err := module.RemoveProfile(context.Background(), name)
			if err != nil {
				t.Fatalf("removing %q: %v", name, err)
			}
			if want := append([]string{"pentest"}, names[i+1:]...); !slices.Equal(profiles, want) {
				t.Fatalf("removing %q:\nwanted:\n%q\ngot:\n%q", name, want, profiles)
			}
			if _, err := os.Stat(profileData); err != nil {
				t.Fatalf("removing %q deleted another profile's data: %v", name, err)
			}
		}
	})

	t.Run("should keep the directory of a profile whose name differs only in case", func(t *testing.T) {
		configDir := t.TempDir()
		module := NewChrome(newChromeTestProxy(t, configDir), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		for _, name := range []string{"pentest", "PENTEST"} {
			if _, err := module.AddProfile(context.Background(), name); err != nil {
				t.Fatalf("adding %q: %v", name, err)
			}
		}
		profileDir := filepath.Join(configDir, "chrome_profiles", "pentest")
		if err := os.MkdirAll(profileDir, 0700); err != nil {
			t.Fatalf("creating profile directory: %v", err)
		}
		profiles, err := module.RemoveProfile(context.Background(), "PENTEST")
		if err != nil || !slices.Equal(profiles, []string{"pentest"}) {
			t.Fatalf("\nwanted:\n[pentest]\ngot:\n%v, %v", profiles, err)
		}
		if _, err := os.Stat(profileDir); err != nil {
			t.Fatalf("removing PENTEST deleted the data of pentest: %v", err)
		}
	})
}

func TestChromePaths(t *testing.T) {
	t.Parallel()

	t.Run("should classify invalid duplicate and missing paths", func(t *testing.T) {
		module := NewChrome(newChromeTestProxy(t, t.TempDir()), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		path := marasichrome.PathConfig{OS: "linux", Path: "/chrome"}
		if _, err := module.AddPath(context.Background(), path); err != nil {
			t.Fatalf("adding path: %v", err)
		}
		if _, err := module.AddPath(context.Background(), path); !errors.Is(err, ErrChromePathAlreadyExists) {
			t.Fatalf("\nwanted:\npath already exists\ngot:\n%v", err)
		}
		if _, err := module.RemovePath(context.Background(), marasichrome.PathConfig{OS: "linux", Path: "/missing"}); !errors.Is(err, ErrChromeNotFound) {
			t.Fatalf("\nwanted:\npath not found\ngot:\n%v", err)
		}
		if _, err := module.AddPath(context.Background(), marasichrome.PathConfig{OS: "plan9", Path: "/chrome"}); !errors.Is(err, ErrInvalidChromeRequest) {
			t.Fatalf("\nwanted:\ninvalid chrome request\ngot:\n%v", err)
		}
	})

	t.Run("should reread the config before mutations and lists", func(t *testing.T) {
		configDir := t.TempDir()
		firstProxy := newChromeTestProxy(t, configDir)
		secondProxy := newChromeTestProxy(t, configDir)
		listener := &statusListener{status: ListenerStatus{Status: ListenerInactive}}
		first := NewChrome(firstProxy, listener, io.Discard)
		second := NewChrome(secondProxy, listener, io.Discard)

		firstPath := marasichrome.PathConfig{OS: "linux", Path: "/first/chrome"}
		secondPath := marasichrome.PathConfig{OS: "darwin", Path: "/second/chrome"}
		if _, err := first.AddPath(context.Background(), firstPath); err != nil {
			t.Fatalf("adding first path: %v", err)
		}
		if _, err := second.AddPath(context.Background(), secondPath); err != nil {
			t.Fatalf("adding second path: %v", err)
		}

		paths, err := first.Paths(context.Background())
		if err != nil {
			t.Fatalf("listing paths: %v", err)
		}
		if len(paths) != 2 || paths[0] != firstPath || paths[1] != secondPath {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", []marasichrome.PathConfig{firstPath, secondPath}, paths)
		}
		paths, err = second.RemovePath(context.Background(), firstPath)
		if err != nil {
			t.Fatalf("removing first path: %v", err)
		}
		if len(paths) != 1 || paths[0] != secondPath {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", []marasichrome.PathConfig{secondPath}, paths)
		}
	})

	t.Run("should serialize overlapping mutations without losing an add", func(t *testing.T) {
		configDir := t.TempDir()
		module := NewChrome(newChromeTestProxy(t, configDir), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		paths := []marasichrome.PathConfig{
			{OS: "linux", Path: "/first/chrome"},
			{OS: "darwin", Path: "/second/chrome"},
		}
		errs := make(chan error, len(paths))
		start := make(chan struct{})
		for _, path := range paths {
			go func() {
				<-start
				_, err := module.AddPath(context.Background(), path)
				errs <- err
			}()
		}
		close(start)
		for range paths {
			if err := <-errs; err != nil {
				t.Fatalf("adding path: %v", err)
			}
		}
		got, err := module.Paths(context.Background())
		if err != nil {
			t.Fatalf("listing paths: %v", err)
		}
		if len(got) != len(paths) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", paths, got)
		}
	})

	t.Run("should preserve overlapping adds from separate processes", func(t *testing.T) {
		configDir := t.TempDir()
		module := NewChrome(newChromeTestProxy(t, configDir), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		barrier := filepath.Join(configDir, "start-adds")
		executable, err := os.Executable()
		if err != nil {
			t.Fatalf("finding test executable: %v", err)
		}

		commands := make([]*exec.Cmd, 2)
		outputs := make([]bytes.Buffer, len(commands))
		for i := range commands {
			ready := filepath.Join(configDir, "ready-"+string(rune('0'+i)))
			command := exec.Command(executable, "-test.run=^TestChromeProcessAdd$")
			command.Env = append(os.Environ(),
				"MARASI_CHROME_PROCESS_CONFIG="+configDir,
				"MARASI_CHROME_PROCESS_READY="+ready,
				"MARASI_CHROME_PROCESS_BARRIER="+barrier,
				"MARASI_CHROME_PROCESS_PATH=/process/"+string(rune('0'+i)),
			)
			command.Stdout = &outputs[i]
			command.Stderr = &outputs[i]
			if err := command.Start(); err != nil {
				t.Fatalf("starting helper process: %v", err)
			}
			commands[i] = command
			t.Cleanup(func() {
				if command.ProcessState == nil {
					_ = command.Process.Kill()
					_ = command.Wait()
				}
			})
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("helper process did not become ready")
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if err := os.WriteFile(barrier, nil, 0600); err != nil {
			t.Fatalf("releasing helper processes: %v", err)
		}
		for i, command := range commands {
			if err := command.Wait(); err != nil {
				t.Fatalf("helper process failed: %v\n%s", err, outputs[i].String())
			}
		}

		paths, err := module.Paths(context.Background())
		if err != nil {
			t.Fatalf("listing paths: %v", err)
		}
		if len(paths) != 2 {
			t.Fatalf("\nwanted:\ntwo process additions\ngot:\n%v", paths)
		}
	})
}

func TestChromeProcessAdd(t *testing.T) {
	configDir := os.Getenv("MARASI_CHROME_PROCESS_CONFIG")
	if configDir == "" {
		return
	}
	if err := os.WriteFile(os.Getenv("MARASI_CHROME_PROCESS_READY"), nil, 0600); err != nil {
		t.Fatalf("writing process ready file: %v", err)
	}
	barrier := os.Getenv("MARASI_CHROME_PROCESS_BARRIER")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(barrier); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for process barrier")
		}
		time.Sleep(10 * time.Millisecond)
	}
	module := NewChrome(newChromeTestProxy(t, configDir), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
	path := marasichrome.PathConfig{OS: "linux", Path: os.Getenv("MARASI_CHROME_PROCESS_PATH")}
	if _, err := module.AddPath(context.Background(), path); err != nil {
		t.Fatalf("adding process path: %v", err)
	}
}

func TestChromeLockCancellation(t *testing.T) {
	t.Parallel()

	t.Run("should reread the config while another handle locks the yaml file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows denies a read of a byte-range locked file, so this lock is held on the sidecar instead")
		}
		configDir := t.TempDir()
		module := NewChrome(newChromeTestProxy(t, configDir), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		yamlLock, err := os.OpenFile(filepath.Join(configDir, "marasi_config.yaml"), os.O_RDWR, 0600)
		if err != nil {
			t.Fatalf("opening config file: %v", err)
		}
		defer yamlLock.Close()
		if err := filelock.TryLock(yamlLock); err != nil {
			t.Fatalf("locking config file: %v", err)
		}
		defer filelock.Unlock(yamlLock)

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if _, err = module.Paths(ctx); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
	})

	t.Run("should honor cancellation while waiting for the config file lock", func(t *testing.T) {
		configDir := t.TempDir()
		module := NewChrome(newChromeTestProxy(t, configDir), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		lock, err := os.OpenFile(filepath.Join(configDir, configLockFile), os.O_RDWR|os.O_CREATE, 0600)
		if err != nil {
			t.Fatalf("opening config lock: %v", err)
		}
		defer lock.Close()
		if err := filelock.TryLock(lock); err != nil {
			t.Fatalf("locking config: %v", err)
		}
		defer filelock.Unlock(lock)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err = module.Paths(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("\nwanted:\ncontext deadline exceeded\ngot:\n%v", err)
		}
	})
}

// assertQuietChromeArgs checks the newline-separated arguments a fake Chrome
// recorded against the quieting rules of docs/adr/2026-10-20-chrome-is-quieted-with-switches-and-compass-takes-the-rest.md.
func assertQuietChromeArgs(t *testing.T, recorded string) {
	t.Helper()
	args := strings.Split(strings.TrimSpace(recorded), "\n")
	has := func(arg string) bool {
		for _, a := range args {
			if a == arg {
				return true
			}
		}
		return false
	}

	var disableFeatures []string
	for _, a := range args {
		if strings.HasPrefix(a, "--disable-features=") {
			disableFeatures = append(disableFeatures, a)
		}
	}
	if len(disableFeatures) != 1 {
		t.Fatalf("\nwanted:\none --disable-features argument\ngot:\n%v", disableFeatures)
	}
	features := map[string]bool{}
	for _, f := range strings.Split(strings.TrimPrefix(disableFeatures[0], "--disable-features="), ",") {
		features[f] = true
	}
	for _, want := range []string{
		"NetworkPrediction",
		"OmniboxUIExperimentMaxAutocompleteMatches",
		"AimEnabled",
		"OptimizationHints",
		"NetworkTimeServiceQuerying",
		"Translate",
		"MediaRouter",
		"DialMediaRouteProvider",
		"AutofillServerCommunication",
		"CertificateTransparencyComponentUpdater",
		"InterestFeedContentSuggestions",
	} {
		if !features[want] {
			t.Errorf("\nwanted disabled feature:\n%s\ngot:\n%s", want, disableFeatures[0])
		}
	}

	for _, want := range []string{
		"--disable-component-extensions-with-background-pages",
		"--no-default-browser-check",
		"--disable-breakpad",
		"--disable-search-engine-choice-screen",
		"--proxy-bypass-list=<-loopback>",
	} {
		if !has(want) {
			t.Errorf("\nwanted argument:\n%s\ngot:\n%s", want, recorded)
		}
	}

	for _, unwanted := range []string{
		"--no-service-autorun",
		"--disable-client-side-phishing-detection",
		"--disable-search-engine-choice",
		"--disable-suggestions-service",
		"--disable-search-geolocation-disclosure",
		"--disable-omnibox-autocomplete-offers",
		"--disable-extensions",
		"--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
		"--disable-popup-blocking",
		"--use-mock-keychain",
	} {
		if has(unwanted) {
			t.Errorf("\nwanted no argument:\n%s\ngot:\n%s", unwanted, recorded)
		}
	}
	for _, a := range args {
		if strings.HasPrefix(a, "--password-store=") || strings.HasPrefix(a, "--host-resolver-rules=") {
			t.Errorf("\nwanted no argument:\n%s\ngot:\n%s", a, recorded)
		}
		if strings.HasPrefix(a, "--proxy-bypass-list=") && a != "--proxy-bypass-list=<-loopback>" {
			t.Errorf("\nwanted only the loopback proxy bypass\ngot:\n%s", a)
		}
	}
}

func TestChromeStart(t *testing.T) {
	t.Parallel()

	t.Run("should start the default profile against the active listener endpoint", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("test executable is a shell script")
		}
		configDir := t.TempDir()
		argsPath := filepath.Join(configDir, "args")
		executable := filepath.Join(configDir, "chrome")
		script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + argsPath + ".tmp\" && mv \"" + argsPath + ".tmp\" \"" + argsPath + "\"\n"
		if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
			t.Fatalf("writing fake Chrome: %v", err)
		}
		secondArgsPath := filepath.Join(configDir, "second-args")
		secondExecutable := filepath.Join(configDir, "second-chrome")
		secondScript := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + secondArgsPath + ".tmp\" && mv \"" + secondArgsPath + ".tmp\" \"" + secondArgsPath + "\"\n"
		if err := os.WriteFile(secondExecutable, []byte(secondScript), 0700); err != nil {
			t.Fatalf("writing second fake Chrome: %v", err)
		}

		proxy := newChromeTestProxy(t, configDir)
		proxy.Addr = "stale.invalid"
		proxy.Port = "1"
		proxy.SPKIHash = "test-spki"
		module := NewChrome(proxy, &statusListener{status: activeListenerStatus("[::1]:43210")}, io.Discard)
		writer := NewChrome(newChromeTestProxy(t, configDir), &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		if _, err := writer.AddPath(context.Background(), marasichrome.PathConfig{OS: runtime.GOOS, Path: executable}); err != nil {
			t.Fatalf("adding executable path: %v", err)
		}
		if _, err := writer.AddPath(context.Background(), marasichrome.PathConfig{OS: runtime.GOOS, Path: secondExecutable}); err != nil {
			t.Fatalf("adding second executable path: %v", err)
		}

		result, err := module.Start(context.Background(), "", ChromeStartOptions{})
		if err != nil {
			t.Fatalf("starting Chrome: %v", err)
		}
		if result.Profile != "default-profile" || result.CDP != nil {
			t.Fatalf("\nwanted:\ndefault-profile without a CDP endpoint\ngot:\n%+v", result)
		}

		wants := []string{
			"--proxy-server=http://[::1]:43210",
			"--ignore-certificate-errors-spki-list=test-spki",
			"--user-data-dir=" + filepath.Join(configDir, "chrome_profiles", "default-profile"),
		}
		var got string
		var readErr error
		deadline := time.Now().Add(10 * time.Second)
		for {
			args, err := os.ReadFile(argsPath)
			readErr = err
			if err == nil {
				got = string(args)
				missing := false
				for _, want := range wants {
					if !strings.Contains(got, want) {
						missing = true
						break
					}
				}
				if !missing {
					break
				}
			}
			if !time.Now().Before(deadline) {
				t.Fatalf("\nwanted arguments containing:\n%s\ngot:\n%s\nread error:\n%v", strings.Join(wants, "\n"), got, readErr)
			}
			time.Sleep(10 * time.Millisecond)
		}
		assertQuietChromeArgs(t, got)
		if strings.Contains(got, "--remote-debugging-port") {
			t.Fatalf("\nwanted:\nno CDP switch without CDP requested\ngot:\n%s", got)
		}
		if _, err := os.Stat(secondArgsPath); !os.IsNotExist(err) {
			t.Fatalf("\nwanted:\nfirst configured executable to start\ngot second executable result:\n%v", err)
		}
		profiles, err := module.Profiles(context.Background())
		if err != nil || len(profiles) != 0 {
			t.Fatalf("\nwanted:\nno registered profiles\ngot:\n%v, %v", profiles, err)
		}
	})

	t.Run("should reject inactive listeners and missing named profiles", func(t *testing.T) {
		configDir := t.TempDir()
		proxy := newChromeTestProxy(t, configDir)
		inactive := NewChrome(proxy, &statusListener{status: ListenerStatus{Status: ListenerInactive}}, io.Discard)
		if _, err := inactive.Start(context.Background(), " default-profile ", ChromeStartOptions{}); !errors.Is(err, ErrListenerInactive) {
			t.Fatalf("\nwanted:\nlistener inactive\ngot:\n%v", err)
		}

		active := NewChrome(proxy, &statusListener{status: activeListenerStatus("127.0.0.1:43210")}, io.Discard)
		if _, err := active.Start(context.Background(), "missing", ChromeStartOptions{CDP: true}); !errors.Is(err, ErrChromeNotFound) {
			t.Fatalf("\nwanted:\nchrome profile not found\ngot:\n%v", err)
		}
	})

	t.Run("should classify spawn failures and write the operating system error to the log", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("invalid executable behavior differs on Windows")
		}
		configDir := t.TempDir()
		badExecutable := filepath.Join(configDir, "bad-chrome")
		if err := os.WriteFile(badExecutable, []byte("not an executable format"), 0700); err != nil {
			t.Fatalf("writing bad executable: %v", err)
		}
		proxy := newChromeTestProxy(t, configDir)
		var log bytes.Buffer
		module := NewChrome(proxy, &statusListener{status: activeListenerStatus("127.0.0.1:43210")}, &log)
		if _, err := module.AddPath(context.Background(), marasichrome.PathConfig{OS: runtime.GOOS, Path: badExecutable}); err != nil {
			t.Fatalf("adding bad executable: %v", err)
		}

		if _, err := module.Start(context.Background(), "default-profile", ChromeStartOptions{}); !errors.Is(err, ErrChromeUnavailable) {
			t.Fatalf("\nwanted:\nchrome unavailable\ngot:\n%v", err)
		}
		if !strings.Contains(log.String(), "starting Chrome:") || !strings.Contains(log.String(), "exec format error") {
			t.Fatalf("\nwanted:\noperating system spawn error in log\ngot:\n%s", log.String())
		}
	})
}

// writeCDPFakeChrome writes a fake Chrome that records its arguments and, when
// it is given --remote-debugging-port=0 and devToolsActivePort is not empty,
// writes that content to DevToolsActivePort in its user-data-dir, as Chrome does.
func writeCDPFakeChrome(t *testing.T, dir, devToolsActivePort string) (executable, argsPath string) {
	t.Helper()
	argsPath = filepath.Join(dir, "args")
	executable = filepath.Join(dir, "chrome")
	script := "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$arg\" in\n" +
		"    --user-data-dir=*) profile=\"${arg#--user-data-dir=}\" ;;\n" +
		"    --remote-debugging-port=0) cdp=1 ;;\n" +
		"  esac\n" +
		"done\n" +
		"if [ -n \"$cdp\" ] && [ -n '" + devToolsActivePort + "' ]; then\n" +
		"  mkdir -p \"$profile\" && printf '" + devToolsActivePort + "' > \"$profile/DevToolsActivePort.$$.tmp\" && mv \"$profile/DevToolsActivePort.$$.tmp\" \"$profile/DevToolsActivePort\"\n" +
		"fi\n" +
		"printf '%s\\n' \"$@\" > \"" + argsPath + ".$$.tmp\" && mv \"" + argsPath + ".$$.tmp\" \"" + argsPath + "\"\n"
	if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
		t.Fatalf("writing fake Chrome: %v", err)
	}
	return executable, argsPath
}

// startCDPVersionServer answers /json/version as a Chrome CDP endpoint whose
// browser websocket path is browserPath, and returns its port.
func startCDPVersionServer(t *testing.T, browserPath string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/version" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"Browser":"Chrome/155.0.8059.85","webSocketDebuggerUrl":"ws://%s%s"}`, r.Host, browserPath)
	}))
	t.Cleanup(server.Close)
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("reading test server port: %v", err)
	}
	return port
}

func readFakeChromeArgs(t *testing.T, argsPath string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		args, err := os.ReadFile(argsPath)
		if err == nil {
			return string(args)
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("reading fake Chrome arguments: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestChromeStartCDP(t *testing.T) {
	t.Parallel()

	newModule := func(t *testing.T, configDir, executable string) *Chrome {
		t.Helper()
		module := NewChrome(newChromeTestProxy(t, configDir), &statusListener{status: activeListenerStatus("127.0.0.1:43210")}, io.Discard)
		if _, err := module.AddPath(context.Background(), marasichrome.PathConfig{OS: runtime.GOOS, Path: executable}); err != nil {
			t.Fatalf("adding executable path: %v", err)
		}
		if _, err := module.AddProfile(context.Background(), "pentest"); err != nil {
			t.Fatalf("adding profile: %v", err)
		}
		return module
	}

	t.Run("should start Chrome with a CDP endpoint and report it once it answers", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("test executable is a shell script")
		}
		configDir := t.TempDir()
		browserPath := "/devtools/browser/0b5e1a52-6a43-4b8e-9d6c-1f0e3c5b7a10"
		port := startCDPVersionServer(t, browserPath)
		executable, argsPath := writeCDPFakeChrome(t, configDir, port+`\n`+browserPath)
		module := newModule(t, configDir, executable)

		result, err := module.Start(context.Background(), "pentest", ChromeStartOptions{CDP: true})
		if err != nil {
			t.Fatalf("starting Chrome with CDP: %v", err)
		}
		want := CDPEndpoint{HTTP: "http://127.0.0.1:" + port, WS: "ws://127.0.0.1:" + port + browserPath, Reused: false}
		if result.Profile != "pentest" || result.CDP == nil || *result.CDP != want {
			t.Fatalf("\nwanted:\npentest with %+v\ngot:\n%+v (cdp %+v)", want, result, result.CDP)
		}
		args := readFakeChromeArgs(t, argsPath)
		if !strings.Contains(args, "--remote-debugging-port=0\n") {
			t.Fatalf("\nwanted:\n--remote-debugging-port=0 among arguments\ngot:\n%s", args)
		}
	})

	t.Run("should report a profile running without CDP when no endpoint appears", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("test executable is a shell script")
		}
		configDir := t.TempDir()
		executable, argsPath := writeCDPFakeChrome(t, configDir, "")
		module := newModule(t, configDir, executable)
		module.cdpWait = 300 * time.Millisecond

		result, err := module.Start(context.Background(), "pentest", ChromeStartOptions{CDP: true})
		if !errors.Is(err, ErrChromeRunningWithoutCDP) {
			t.Fatalf("\nwanted:\nchrome profile running without CDP\ngot:\n%+v, %v", result, err)
		}
		if !strings.Contains(err.Error(), "pentest") || !strings.Contains(err.Error(), "--cdp") {
			t.Fatalf("\nwanted:\nerror naming the profile and --cdp\ngot:\n%v", err)
		}
		readFakeChromeArgs(t, argsPath)
	})

	t.Run("should release the config lock while waiting for the CDP endpoint", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("test executable is a shell script")
		}
		configDir := t.TempDir()
		executable, argsPath := writeCDPFakeChrome(t, configDir, "")
		module := newModule(t, configDir, executable)
		module.cdpWait = 3 * time.Second

		started := make(chan error, 1)
		go func() {
			_, err := module.Start(context.Background(), "pentest", ChromeStartOptions{CDP: true})
			started <- err
		}()
		readFakeChromeArgs(t, argsPath)

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := module.Profiles(ctx); err != nil {
			t.Fatalf("\nwanted:\nprofiles listed while Start waits for the CDP endpoint\ngot:\n%v", err)
		}
		if _, err := module.AddProfile(ctx, "second"); err != nil {
			t.Fatalf("\nwanted:\nprofile added while Start waits for the CDP endpoint\ngot:\n%v", err)
		}
		if err := <-started; !errors.Is(err, ErrChromeRunningWithoutCDP) {
			t.Fatalf("\nwanted:\nchrome profile running without CDP\ngot:\n%v", err)
		}
	})

	t.Run("should reuse a live CDP endpoint and open a window without the CDP switch", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("test executable is a shell script")
		}
		configDir := t.TempDir()
		browserPath := "/devtools/browser/7d1c2b9e-3f4a-4c5d-8e6f-0a1b2c3d4e5f"
		port := startCDPVersionServer(t, browserPath)
		writeDevToolsActivePort(t, configDir, "pentest", port+"\n"+browserPath+"\n")
		executable, argsPath := writeCDPFakeChrome(t, configDir, "")
		module := newModule(t, configDir, executable)

		result, err := module.Start(context.Background(), "pentest", ChromeStartOptions{CDP: true})
		if err != nil {
			t.Fatalf("starting Chrome with CDP: %v", err)
		}
		want := CDPEndpoint{HTTP: "http://127.0.0.1:" + port, WS: "ws://127.0.0.1:" + port + browserPath, Reused: true}
		if result.CDP == nil || *result.CDP != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v (cdp %+v)", want, result, result.CDP)
		}
		args := readFakeChromeArgs(t, argsPath)
		if strings.Contains(args, "--remote-debugging-port") {
			t.Fatalf("\nwanted:\nno CDP switch when reusing a live CDP endpoint\ngot:\n%s", args)
		}
	})

	staleCases := []struct {
		name  string
		stale func(t *testing.T) string
	}{
		{
			name: "a closed port",
			stale: func(t *testing.T) string {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatalf("reserving a port: %v", err)
				}
				_, port, _ := net.SplitHostPort(listener.Addr().String())
				listener.Close()
				return port + "\n/devtools/browser/5a4b3c2d-1e0f-4a9b-8c7d-6e5f4a3b2c1d\n"
			},
		},
		{
			name: "a different browser path",
			stale: func(t *testing.T) string {
				port := startCDPVersionServer(t, "/devtools/browser/11111111-2222-4333-8444-555555555555")
				return port + "\n/devtools/browser/66666666-7777-4888-9999-000000000000\n"
			},
		},
	}
	for _, tc := range staleCases {
		t.Run("should ignore a DevToolsActivePort pointing at "+tc.name+" and start with a new CDP endpoint", func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("test executable is a shell script")
			}
			configDir := t.TempDir()
			writeDevToolsActivePort(t, configDir, "pentest", tc.stale(t))
			browserPath := "/devtools/browser/0b5e1a52-6a43-4b8e-9d6c-1f0e3c5b7a10"
			port := startCDPVersionServer(t, browserPath)
			executable, argsPath := writeCDPFakeChrome(t, configDir, port+`\n`+browserPath)
			module := newModule(t, configDir, executable)

			result, err := module.Start(context.Background(), "pentest", ChromeStartOptions{CDP: true})
			if err != nil {
				t.Fatalf("starting Chrome with CDP: %v", err)
			}
			want := CDPEndpoint{HTTP: "http://127.0.0.1:" + port, WS: "ws://127.0.0.1:" + port + browserPath, Reused: false}
			if result.CDP == nil || *result.CDP != want {
				t.Fatalf("\nwanted:\n%+v\ngot:\n%+v (cdp %+v)", want, result, result.CDP)
			}
			args := readFakeChromeArgs(t, argsPath)
			if !strings.Contains(args, "--remote-debugging-port=0\n") {
				t.Fatalf("\nwanted:\n--remote-debugging-port=0 among arguments\ngot:\n%s", args)
			}
		})
	}

	t.Run("should not report a CDP endpoint on plain start when the profile has a live one", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("test executable is a shell script")
		}
		configDir := t.TempDir()
		browserPath := "/devtools/browser/7d1c2b9e-3f4a-4c5d-8e6f-0a1b2c3d4e5f"
		port := startCDPVersionServer(t, browserPath)
		writeDevToolsActivePort(t, configDir, "pentest", port+"\n"+browserPath+"\n")
		executable, argsPath := writeCDPFakeChrome(t, configDir, "")
		module := newModule(t, configDir, executable)

		result, err := module.Start(context.Background(), "pentest", ChromeStartOptions{})
		if err != nil {
			t.Fatalf("starting Chrome: %v", err)
		}
		if result.Profile != "pentest" || result.CDP != nil {
			t.Fatalf("\nwanted:\npentest without a CDP endpoint\ngot:\n%+v (cdp %+v)", result, result.CDP)
		}
		readFakeChromeArgs(t, argsPath)
	})
}

// writeDevToolsActivePort writes a DevToolsActivePort into the chrome
// profile's user-data-dir, as a running Chrome with CDP does.
func writeDevToolsActivePort(t *testing.T, configDir, profile, content string) {
	t.Helper()
	dir := filepath.Join(configDir, "chrome_profiles", profile)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("creating chrome profile directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "DevToolsActivePort"), []byte(content), 0600); err != nil {
		t.Fatalf("writing DevToolsActivePort: %v", err)
	}
}
