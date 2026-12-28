package main

import (
	"encoding/json"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
)

const packTestManifest = `{"id":"tfkr/pack-test","name":"Pack Test","version":"1.2.3","permissions":["hooks:read"]}`

// writeExtensionFolder writes files under a new folder named "source" and
// returns its path. Its parent is empty, so a test sees what packing adds.
func writeExtensionFolder(t *testing.T, files map[string]string) string {
	t.Helper()
	folder := filepath.Join(t.TempDir(), "source")
	for name, content := range files {
		path := filepath.Join(folder, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return folder
}

// readFolder returns every file under folder by slash-separated path.
func readFolder(t *testing.T, folder string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := fs.WalkDir(os.DirFS(folder), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(folder, filepath.FromSlash(name)))
		files[name] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func readPackage(t *testing.T, path string) *domain.ExtensionPackage {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := domain.ParseExtensionArchive(raw)
	if err != nil {
		t.Fatalf("\nwanted:\na valid extension package\ngot:\n%v", err)
	}
	return pkg
}

func TestExtensionPackCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	// Packing needs no instance, so an unusable instance name must not stop it.
	pack := func(t *testing.T, args ...string) (string, string, error) {
		return runMarasi(binary, append([]string{"--config-dir", t.TempDir(), "--instance", "../bad", "extension", "pack"}, args...)...)
	}

	t.Run("should generate the index from the evaluated modules and leave the folder unchanged", func(t *testing.T) {
		source := map[string]string{
			"manifest.json": packTestManifest,
			"index.json":    `{"hooks":["response"],"routes":{"gone":{}}}`,
			"hooks.lua":     `return { request = function(req) end }`,
			"routes.lua":    `local names = require("names"); return { [names.echo] = { readonly = true, description = "Echo", handler = function(i) return i end } }`,
			"lib/names.lua": `return { echo = "echo" }`,
		}
		folder := writeExtensionFolder(t, source)

		stdout, stderr, err := pack(t, folder)
		output := filepath.Join(filepath.Dir(folder), "tfkr-pack-test.marasi-ext")
		if err != nil || stdout != output+"\n" {
			t.Fatalf("\nwanted:\n%q on stdout\ngot:\nstdout %q, stderr %q, error %v", output, stdout, stderr, err)
		}
		pkg := readPackage(t, output)
		if want := "packed tfkr/pack-test 1.2.3 (digest " + pkg.Digest + ")\n"; stderr != want {
			t.Errorf("\nwanted:\n%q\ngot:\n%q", want, stderr)
		}
		wantRoute := domain.ExtensionIndexRoute{ReadOnly: true, Description: "Echo"}
		if !slices.Equal(pkg.Index.Hooks, []domain.ExtensionHook{"request"}) || len(pkg.Index.Routes) != 1 || pkg.Index.Routes["echo"] != wantRoute {
			t.Errorf("\nwanted:\nhook request and route echo %+v\ngot:\n%+v", wantRoute, pkg.Index)
		}
		if got := readFolder(t, folder); !maps.Equal(got, source) {
			t.Errorf("\nwanted:\n%v\ngot:\n%v", source, got)
		}
	})

	t.Run("should take only package files and keep their bytes", func(t *testing.T) {
		packed := map[string]string{
			"manifest.json":       packTestManifest,
			"hooks.lua":           "return { request = function(req) end }\r\n",
			"assets/index.html":   "<!doctype html>\r\n<script src=\"app.js\"></script>  \n",
			"assets/app.js":       "import './x.js' ;\n\n// comment\n",
			"assets/css/site.css": "body  {  color : red }\n",
		}
		source := maps.Clone(packed)
		for _, name := range []string{
			"README.md", ".gitignore", ".git/config", "ui/src/main.js", "ui/lib/x.lua",
			"lib/notes.txt", "assets/.DS_Store", "assets/.cache/x.js", "lib/.swap.lua",
		} {
			source[name] = "left out"
		}
		folder := writeExtensionFolder(t, source)
		output := filepath.Join(t.TempDir(), "out.marasi-ext")

		if stdout, stderr, err := pack(t, folder, "--output", output); err != nil || stdout != output+"\n" {
			t.Fatalf("\nwanted:\n%q on stdout\ngot:\nstdout %q, stderr %q, error %v", output, stdout, stderr, err)
		}
		got := map[string]string{}
		for name, content := range readPackage(t, output).Files {
			if name != "index.json" {
				got[name] = string(content)
			}
		}
		if !maps.Equal(got, packed) {
			t.Errorf("\nwanted:\n%q\ngot:\n%q", packed, got)
		}
	})

	t.Run("should pack the current directory by default and give the same digest twice", func(t *testing.T) {
		folder := writeExtensionFolder(t, map[string]string{
			"manifest.json": packTestManifest,
			"routes.lua":    `return { a = function() end, b = function() end, c = function() end }`,
			"assets/a.txt":  "a",
		})
		var archives, digests []string
		for range 2 {
			output := filepath.Join(t.TempDir(), "out.marasi-ext")
			if _, stderr, err := runMarasiInDir(binary, folder, "extension", "pack", "--output", output); err != nil {
				t.Fatalf("packing: %v: %s", err, stderr)
			}
			raw, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			archives = append(archives, string(raw))
			digests = append(digests, readPackage(t, output).Digest)
		}
		if digests[0] != digests[1] || archives[0] != archives[1] {
			t.Errorf("\nwanted:\nthe same package twice\ngot:\ndigests %v, equal archives %v", digests, archives[0] == archives[1])
		}
	})

	t.Run("should print errors and warnings with file and line and write nothing", func(t *testing.T) {
		folder := writeExtensionFolder(t, map[string]string{
			"manifest.json": packTestManifest,
			"hooks.lua":     "return {\n  request = function(req)\n    local x = = 1\n  end,\n}\n",
			"routes.lua":    "local n = 1\nerror('boom')\n",
			"lib/a.lua":     "return function(s)\n  return s:upper()\nend\n",
		})
		output := filepath.Join(t.TempDir(), "out.marasi-ext")

		stdout, stderr, err := pack(t, folder, "--output", output)
		if err == nil || stdout != "" {
			t.Fatalf("\nwanted:\na non-zero exit and empty stdout\ngot:\nstdout %q, error %v", stdout, err)
		}
		for _, want := range []string{"\nhooks.lua:3: error: ", "\nroutes.lua:2: error: boom", "\nlib/a.lua:2:11: warning: "} {
			if !strings.Contains(stderr, want) {
				t.Errorf("\nwanted:\n%q on stderr\ngot:\n%s", want, stderr)
			}
		}
		if _, err := os.Stat(output); !os.IsNotExist(err) {
			t.Errorf("\nwanted:\nno package\ngot:\n%v", err)
		}

		stdout, stderr, err = pack(t, folder, "--output", output, "--json")
		assertJSONCommandError(t, stdout, stderr, err, `hooks.lua:3: error: `)
	})

	t.Run("should print warnings and still pack", func(t *testing.T) {
		folder := writeExtensionFolder(t, map[string]string{
			"manifest.json": packTestManifest,
			"hooks.lua":     "return {\n  request = function(req)\n    string.upper('x')\n  end,\n}\n",
		})
		stdout, stderr, err := pack(t, folder)
		if err != nil || !strings.HasPrefix(stderr, "hooks.lua:3:5: warning: ") || !strings.Contains(stderr, "\npacked tfkr/pack-test 1.2.3 ") {
			t.Fatalf("\nwanted:\na warning, then the packed line\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})

	t.Run("should print one JSON object with --json", func(t *testing.T) {
		folder := writeExtensionFolder(t, map[string]string{"manifest.json": packTestManifest})
		stdout, stderr, err := pack(t, folder, "--json")
		if err != nil || stderr != "" {
			t.Fatalf("\nwanted:\nempty stderr\ngot:\nstderr %q, error %v", stderr, err)
		}
		output := filepath.Join(filepath.Dir(folder), "tfkr-pack-test.marasi-ext")
		quoted, err := json.Marshal(output)
		if err != nil {
			t.Fatal(err)
		}
		want := `{"path":` + string(quoted) + `,"package_id":"tfkr/pack-test","version":"1.2.3","digest":"` + readPackage(t, output).Digest + `","warnings":[]}` + "\n"
		if stdout != want {
			t.Errorf("\nwanted:\n%s\ngot:\n%s", want, stdout)
		}
	})

	t.Run("should refuse to write the package into the folder", func(t *testing.T) {
		folder := writeExtensionFolder(t, map[string]string{"manifest.json": packTestManifest, "assets/a.txt": "a"})
		for _, output := range []string{"manifest.json", "assets/out.marasi-ext"} {
			_, stderr, err := pack(t, folder, "--output", filepath.Join(folder, filepath.FromSlash(output)))
			if err == nil || !strings.Contains(stderr, "inside the extension folder") {
				t.Errorf("\nwanted:\na refusal to write %s\ngot:\nstderr %q, error %v", output, stderr, err)
			}
		}
		if got := readFolder(t, folder); len(got) != 2 || got["manifest.json"] != packTestManifest {
			t.Errorf("\nwanted:\nan unchanged folder\ngot:\n%v", got)
		}
	})

	t.Run("should refuse a symbolic link where a package file belongs", func(t *testing.T) {
		folder := writeExtensionFolder(t, map[string]string{"manifest.json": packTestManifest, "assets/a.txt": "a"})
		secret := filepath.Join(t.TempDir(), "secret")
		if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secret, filepath.Join(folder, "assets", "link.txt")); err != nil {
			t.Skipf("creating a symbolic link: %v", err)
		}
		if err := os.Symlink(filepath.Dir(secret), filepath.Join(folder, "lib")); err != nil {
			t.Fatal(err)
		}
		_, stderr, err := pack(t, folder)
		if err == nil || !strings.Contains(stderr, "\nassets/link.txt: error: ") || !strings.Contains(stderr, "\nlib: error: ") {
			t.Errorf("\nwanted:\nerrors naming assets/link.txt and lib\ngot:\nstderr %q, error %v", stderr, err)
		}
	})

	t.Run("should fail for a missing folder, a file and a folder without a manifest", func(t *testing.T) {
		folder := writeExtensionFolder(t, map[string]string{"README.md": "x"})
		for _, test := range []struct{ dir, want string }{
			{filepath.Join(folder, "missing"), "reading extension folder"},
			{filepath.Join(folder, "README.md"), "reading extension folder"},
			{folder, "manifest.json: error: "},
		} {
			stdout, stderr, err := pack(t, test.dir)
			if err == nil || stdout != "" || !strings.Contains(stderr, test.want) {
				t.Errorf("\nwanted:\n%q\ngot:\nstdout %q, stderr %q, error %v", test.want, stdout, stderr, err)
			}
		}
	})

	t.Run("should document packing in help", func(t *testing.T) {
		stdout, _, err := pack(t, "--help")
		if err != nil {
			t.Fatalf("extension pack --help: %v", err)
		}
		for _, want := range []string{"pack [DIR]", "--output", "index.json", "manifest.json", "hooks.lua", "routes.lua", "lib/", "assets/", "left out", "never bundled or changed", "service instance", "warnings", ".marasi-ext"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("\nwanted:\n%q in help\ngot:\n%s", want, stdout)
			}
		}
		stdout, _, err = runMarasi(binary, "extension", "--help")
		if err != nil || !strings.Contains(stdout, "\n  pack ") {
			t.Errorf("\nwanted:\npack in extension --help\ngot:\n%s", stdout)
		}
	})
}

// TestExampleExtension packs examples/extensions/auto-highlighter and runs it
// in a real service instance.
func TestExampleExtension(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("service process fixture uses Unix control sockets")
	}
	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	work := func(t *testing.T, args ...string) string {
		t.Helper()
		stdout, stderr, err := runMarasi(binary, append([]string{"--config-dir", configDir, "--instance", "work", "--json"}, args...)...)
		if err != nil {
			t.Fatalf("running %v: %v: stdout %q, stderr %q", args, err, stdout, stderr)
		}
		return stdout
	}
	decode := func(t *testing.T, raw string, into any) {
		t.Helper()
		if err := json.Unmarshal([]byte(raw), into); err != nil {
			t.Fatalf("decoding %q: %v", raw, err)
		}
	}
	t.Cleanup(func() { runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop") })
	var started struct {
		ProxyListener string `json:"proxy_listener"`
	}
	decode(t, work(t, "service", "start", "--project-name", "example", "--port", "0"), &started)

	archive := filepath.Join(t.TempDir(), "example.marasi-ext")
	work(t, "extension", "pack", filepath.Join("..", "..", "examples", "extensions", "auto-highlighter"), "--output", archive)
	var installed struct {
		ID        string `json:"id"`
		PackageID string `json:"package_id"`
		Status    string `json:"status"`
	}
	decode(t, work(t, "extension", "install", "--file", archive), &installed)
	if installed.PackageID != "tfkr/auto-highlighter" || installed.Status != "untrusted" {
		t.Fatalf("\nwanted:\nuntrusted tfkr/auto-highlighter\ngot:\n%+v", installed)
	}

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer origin.Close()
	proxyURL, err := url.Parse("http://" + started.ProxyListener)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	// getWith requests path with a value in header, or no header when it is "".
	getWith := func(path, header string) {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, origin.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if header != "" {
			request.Header.Set(header, "Bearer token")
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("proxying %s: %v", path, err)
		}
		response.Body.Close()
	}

	getWith("/unapproved", "Authorization")
	work(t, "extension", "approve", installed.ID)
	getWith("/plain", "")
	getWith("/authorized", "Authorization")

	work(t, "extension", "settings", "set", "tfkr/auto-highlighter", "header=X-Api-Key", "highlight=5")
	getWith("/other-header", "X-Api-Key")
	getWith("/no-longer-set", "Authorization")
	work(t, "extension", "settings", "set", "tfkr/auto-highlighter", "enabled=false")
	getWith("/off", "X-Api-Key")

	want := map[string]int{"/unapproved": 0, "/plain": 0, "/authorized": 3, "/other-header": 5, "/no-longer-set": 0, "/off": 0}
	var got map[string]int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var list struct {
			Items []struct {
				Path      string `json:"path"`
				Highlight int    `json:"highlight"`
			} `json:"items"`
		}
		decode(t, work(t, "traffic", "list"), &list)
		got = map[string]int{}
		for _, item := range list.Items {
			got[item.Path] = item.Highlight
		}
		if maps.Equal(got, want) {
			break
		}
	}
	if !maps.Equal(got, want) {
		t.Fatalf("\nwanted:\nhighlights %v\ngot:\n%v", want, got)
	}

	var plain struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	decode(t, work(t, "traffic", "list", "--query", `path = "/plain"`), &plain)
	if len(plain.Items) != 1 {
		t.Fatalf("\nwanted:\none /plain pair\ngot:\n%+v", plain.Items)
	}
	var result struct {
		Message string            `json:"message"`
		Open    map[string]string `json:"open"`
	}
	decode(t, work(t, "extension", "run", "tfkr/auto-highlighter", "highlight", plain.Items[0].ID), &result)
	if result.Message != "Highlighted 1 request" {
		t.Errorf("\nwanted:\nHighlighted 1 request\ngot:\n%q", result.Message)
	}
	decode(t, work(t, "extension", "run", "tfkr/auto-highlighter", "show-highlighted"), &result)
	if result.Open["type"] != "query" {
		t.Fatalf("\nwanted:\nan open query\ngot:\n%v", result.Open)
	}
	var highlighted struct {
		Items []struct {
			Path string `json:"path"`
		} `json:"items"`
	}
	decode(t, work(t, "traffic", "list", "--query", result.Open["query"]), &highlighted)
	paths := map[string]bool{}
	for _, item := range highlighted.Items {
		paths[item.Path] = true
	}
	if want := map[string]bool{"/plain": true, "/other-header": true}; !maps.Equal(paths, want) {
		t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, paths)
	}
}
