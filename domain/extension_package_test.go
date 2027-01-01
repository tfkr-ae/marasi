package domain_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

func TestValidatePackageID(t *testing.T) {
	t.Parallel()

	t.Run("should accept valid author-qualified package ids", func(t *testing.T) {
		valid := []string{
			"tfkr/archive",
			"a/b",
			"author-1/slug_2.3-rc1",
			strings.Repeat("a", 32) + "/" + strings.Repeat("b", 64),
		}
		for _, id := range valid {
			if err := domain.ValidatePackageID(id); err != nil {
				t.Fatalf("\nwanted:\nvalid package id %q\ngot:\n%v", id, err)
			}
			author, slug, err := domain.ParsePackageID(id)
			if err != nil {
				t.Fatalf("\nwanted:\nparsed package id %q\ngot:\n%v", id, err)
			}
			formatted, err := domain.FormatPackageID(author, slug)
			if err != nil || formatted != id {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q (err=%v)", id, formatted, err)
			}
		}
	})

	t.Run("should reject invalid package ids", func(t *testing.T) {
		invalid := []string{
			"",
			"no-slash",
			"/slug",
			"author/",
			"Author/slug",
			"author/Slug",
			"-author/slug",
			"author/-slug",
			"author/.slug",
			"author/_slug",
			"author.dot/slug",
			"author_under/slug",
			"author/slug/extra",
			strings.Repeat("a", 33) + "/slug",
			"author/" + strings.Repeat("b", 65),
			"author/slug with space",
			"../slug",
			"author/..",
		}
		for _, id := range invalid {
			err := domain.ValidatePackageID(id)
			if !errors.Is(err, domain.ErrInvalidPackageID) {
				t.Fatalf("\nwanted:\nErrInvalidPackageID for %q\ngot:\n%v", id, err)
			}
		}
	})
}

func TestComputePackageDigest(t *testing.T) {
	t.Parallel()

	t.Run("should match exact canonical domain-separated sha256 specification", func(t *testing.T) {
		manifest := []byte(`{"id":"tfkr/demo","name":"Demo","version":"1.0.0"}`)
		asset := []byte("hello world")
		files := map[string][]byte{
			"manifest.json":   manifest,
			"assets/note.txt": asset,
		}

		// Independent computation straight from the specification:
		// "marasi-rig-v1\n" followed by sorted UTF-8 POSIX paths with
		// uint64_be(len(path)) || path || uint64_be(len(content)) || content.
		h := sha256.New()
		h.Write([]byte("marasi-rig-v1\n"))
		writeEntry := func(p string, b []byte) {
			var lenBuf [8]byte
			binary.BigEndian.PutUint64(lenBuf[:], uint64(len(p)))
			h.Write(lenBuf[:])
			h.Write([]byte(p))
			binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
			h.Write(lenBuf[:])
			h.Write(b)
		}
		// "assets/note.txt" sorts before "manifest.json".
		writeEntry("assets/note.txt", asset)
		writeEntry("manifest.json", manifest)
		want := hex.EncodeToString(h.Sum(nil))

		got, err := domain.ComputePackageDigest(files)
		if err != nil {
			t.Fatalf("\nwanted:\nno error\ngot:\n%v", err)
		}
		if got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should produce identical digest from zip archive regardless of entry order or metadata", func(t *testing.T) {
		manifest := []byte(`{"id":"tfkr/demo","name":"Demo","version":"1.0.0"}`)
		asset := []byte("ui payload")
		files := map[string][]byte{
			"manifest.json":     manifest,
			"assets/index.html": asset,
		}
		mapDigest, err := domain.ComputePackageDigest(files)
		if err != nil {
			t.Fatalf("\nwanted:\nno error\ngot:\n%v", err)
		}

		zipA := buildTestZip(t, []zipEntry{
			{name: "manifest.json", data: manifest, method: zip.Deflate},
			{name: "assets/index.html", data: asset, method: zip.Deflate},
		})
		zipB := buildTestZip(t, []zipEntry{
			{name: "assets/index.html", data: asset, method: zip.Store},
			{name: "manifest.json", data: manifest, method: zip.Store},
		})

		pkgA, err := domain.ParseExtensionArchive(zipA)
		if err != nil {
			t.Fatalf("\nwanted:\nvalid archive A\ngot:\n%v", err)
		}
		pkgB, err := domain.ParseExtensionArchive(zipB)
		if err != nil {
			t.Fatalf("\nwanted:\nvalid archive B\ngot:\n%v", err)
		}

		if pkgA.Digest != mapDigest || pkgB.Digest != mapDigest {
			t.Fatalf("\nwanted:\n%s\ngot:\nA=%s B=%s", mapDigest, pkgA.Digest, pkgB.Digest)
		}
	})
}

func TestParseExtensionManifestAndIndex(t *testing.T) {
	t.Parallel()

	t.Run("should accept a valid manifest with all fields and known permissions", func(t *testing.T) {
		raw := []byte(`{
			"id": "tfkr/scanner",
			"name": "Scanner",
			"version": "1.2.3",
			"description": "Scans traffic",
			"author": "tfkr",
			"permissions": [
				"hooks:read",
				"hooks:write",
				"traffic:read",
				"traffic:write",
				"logbook:read",
				"logbook:write",
				"launchpad:read",
				"launchpad:write",
				"scope:read",
				"scope:write",
				"waypoints:read",
				"waypoints:write",
				"network",
				"ui:navigate"
			],
			"actions": [
				{"id": "scan-pair", "label": "Scan Pair", "on": "pair", "route": "scan", "confirm": true},
				{"id": "check-finding", "label": "Check Finding", "on": "finding", "route": "check"},
				{"id": "check-tc", "label": "Check Test Case", "on": "test_case", "route": "check"},
				{"id": "run-project", "label": "Run Project", "on": "project", "route": "scan"}
			],
			"secrets": [
				{"key": "api_key", "label": "API Key", "description": "Provider key", "required": true}
			],
			"clients": {"marasi-app": {"tab": "scanner"}},
			"min_api_level": 1
		}`)

		manifest, err := domain.ParseExtensionManifest(raw)
		if err != nil {
			t.Fatalf("\nwanted:\nvalid manifest\ngot:\n%v", err)
		}
		if manifest.ID != "tfkr/scanner" || manifest.Version != "1.2.3" || len(manifest.Permissions) != 14 {
			t.Fatalf("\nwanted:\nparsed manifest fields with 14 permissions\ngot:\n%+v", manifest)
		}
		if !manifest.CompatibleWithAPILevel(1) {
			t.Fatalf("\nwanted:\ncompatible with API level 1\ngot:\nincompatible")
		}
	})

	t.Run("should reject invalid manifest fields and unknown permissions", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
		}{
			{
				name: "missing id",
				raw:  `{"name":"Demo","version":"1.0.0"}`,
			},
			{
				name: "blank name",
				raw:  `{"id":"tfkr/demo","name":"   ","version":"1.0.0"}`,
			},
			{
				name: "name over 64 chars",
				raw:  `{"id":"tfkr/demo","name":"` + strings.Repeat("a", 65) + `","version":"1.0.0"}`,
			},
			{
				name: "untrimmed version",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":" 1.0.0 "}`,
			},
			{
				name: "version over 32 chars",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"` + strings.Repeat("1", 33) + `"}`,
			},
			{
				name: "unknown permission",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","permissions":["shell:exec"]}`,
			},
			{
				name: "legacy hooks:observe permission",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","permissions":["hooks:observe"]}`,
			},
			{
				name: "legacy hooks:modify permission",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","permissions":["hooks:modify"]}`,
			},
			{
				name: "legacy hooks:drop permission",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","permissions":["hooks:drop"]}`,
			},
			{
				name: "legacy hooks:skip permission",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","permissions":["hooks:skip"]}`,
			},
			{
				name: "duplicate permission",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","permissions":["network","network"]}`,
			},
			{
				name: "invalid action target",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","actions":[{"id":"a","label":"A","on":"unknown","route":"r"}]}`,
			},
			{
				name: "missing action route",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","actions":[{"id":"a","label":"A","on":"pair","route":""}]}`,
			},
			{
				name: "invalid action route leading hyphen",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","actions":[{"id":"a","label":"A","on":"pair","route":"-bad"}]}`,
			},
			{
				name: "invalid action route slash",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","actions":[{"id":"a","label":"A","on":"pair","route":"bad/route"}]}`,
			},
			{
				name: "invalid action route over 64 chars",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","actions":[{"id":"a","label":"A","on":"pair","route":"` + strings.Repeat("r", 65) + `"}]}`,
			},
			{
				name: "duplicate action id",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","actions":[{"id":"a","label":"A","on":"pair","route":"r"},{"id":"a","label":"B","on":"project","route":"r"}]}`,
			},
			{
				name: "invalid secret key",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","secrets":[{"key":"bad key/slash","label":"Key"}]}`,
			},
			{
				name: "missing secret label",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","secrets":[{"key":"api_key","label":""}]}`,
			},
			{
				name: "non-object clients",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","clients":["bad"]}`,
			},
			{
				name: "null clients",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","clients":null}`,
			},
			{
				name: "zero min_api_level",
				raw:  `{"id":"tfkr/demo","name":"Demo","version":"1.0.0","min_api_level":0}`,
			},
		}

		for _, tc := range cases {
			_, err := domain.ParseExtensionManifest([]byte(tc.raw))
			if !errors.Is(err, domain.ErrInvalidExtensionManifest) {
				t.Fatalf("\nwanted:\nErrInvalidExtensionManifest for %s\ngot:\n%v", tc.name, err)
			}
		}
	})

	t.Run("should require index.json when lua modules are present, require hooks permission for hooks.lua, and verify actions routes", func(t *testing.T) {
		manifest := []byte(`{
			"id": "tfkr/demo",
			"name": "Demo",
			"version": "1.0.0",
			"permissions": ["hooks:read"],
			"actions": [{"id":"run","label":"Run","on":"pair","route":"scan"}]
		}`)

		// Missing hooks:read/hooks:write when hooks.lua is present.
		_, err := domain.ValidateExtensionPackageFiles(map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/demo","name":"Demo","version":"1.0.0"}`),
			"hooks.lua":     []byte(`return { request = function(req) end }`),
			"index.json":    []byte(`{"hooks":["request"],"routes":{}}`),
		})
		if !errors.Is(err, domain.ErrInvalidExtensionManifest) {
			t.Fatalf("\nwanted:\nErrInvalidExtensionManifest when hooks.lua lacks hooks:read/hooks:write\ngot:\n%v", err)
		}

		// Missing index.json when hooks.lua is present.
		_, err = domain.ValidateExtensionPackageFiles(map[string][]byte{
			"manifest.json": manifest,
			"hooks.lua":     []byte(`return { request = function(req) end }`),
		})
		if !errors.Is(err, domain.ErrInvalidExtensionIndex) {
			t.Fatalf("\nwanted:\nErrInvalidExtensionIndex when hooks.lua lacks index.json\ngot:\n%v", err)
		}

		// Missing index.json when routes.lua is present.
		_, err = domain.ValidateExtensionPackageFiles(map[string][]byte{
			"manifest.json": []byte(`{"id":"tfkr/demo","name":"Demo","version":"1.0.0"}`),
			"routes.lua":    []byte(`return { scan = function() end }`),
		})
		if !errors.Is(err, domain.ErrInvalidExtensionIndex) {
			t.Fatalf("\nwanted:\nErrInvalidExtensionIndex when routes.lua lacks index.json\ngot:\n%v", err)
		}

		// Action route missing from index.json.routes.
		_, err = domain.ValidateExtensionPackageFiles(map[string][]byte{
			"manifest.json": manifest,
			"routes.lua":    []byte(`return { other = function() end }`),
			"index.json":    []byte(`{"hooks":[],"routes":{"other":{}}}`),
		})
		if !errors.Is(err, domain.ErrInvalidExtensionIndex) {
			t.Fatalf("\nwanted:\nErrInvalidExtensionIndex when action route is missing\ngot:\n%v", err)
		}

		// Valid package with hooks.lua, routes.lua, lib, and matching index.json.
		pkg, err := domain.ValidateExtensionPackageFiles(map[string][]byte{
			"manifest.json":  manifest,
			"hooks.lua":      []byte(`return { request = function(req) end }`),
			"routes.lua":     []byte(`return { scan = { readonly = true, handler = function() end } }`),
			"lib/helper.lua": []byte(`return {}`),
			"index.json":     []byte(`{"hooks":["request"],"routes":{"scan":{"readonly":true}}}`),
		})
		if err != nil {
			t.Fatalf("\nwanted:\nvalid package\ngot:\n%v", err)
		}
		if pkg.Index == nil || !pkg.HasHooksLua || !pkg.HasRoutesLua {
			t.Fatalf("\nwanted:\npopulated index and lua flags\ngot:\n%+v", pkg)
		}

		// UI-only package without index.json is valid when no Lua modules or actions exist.
		uiPkg, err := domain.ValidateExtensionPackageFiles(map[string][]byte{
			"manifest.json":     []byte(`{"id":"tfkr/ui","name":"UI Only","version":"1.0.0"}`),
			"assets/index.html": []byte(`<h1>Hello</h1>`),
		})
		if err != nil {
			t.Fatalf("\nwanted:\nvalid ui-only package\ngot:\n%v", err)
		}
		if uiPkg.Index != nil || uiPkg.HasHooksLua || uiPkg.HasRoutesLua {
			t.Fatalf("\nwanted:\nno index or lua modules for ui-only package\ngot:\n%+v", uiPkg)
		}
	})
}

type zipEntry struct {
	name   string
	data   []byte
	method uint16
	mode   fs.FileMode
}

func buildTestZip(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, entry := range entries {
		hdr := &zip.FileHeader{
			Name:   entry.name,
			Method: entry.method,
		}
		if hdr.Method == 0 {
			hdr.Method = zip.Deflate
		}
		if entry.mode != 0 {
			hdr.SetMode(entry.mode)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("creating zip entry %s: %v", entry.name, err)
		}
		if _, err := w.Write(entry.data); err != nil {
			t.Fatalf("writing zip entry %s: %v", entry.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("closing zip writer: %v", err)
	}
	return buf.Bytes()
}

func TestParseExtensionArchiveSafetyLimits(t *testing.T) {
	t.Parallel()

	validManifest := []byte(`{"id":"tfkr/safe","name":"Safe","version":"1.0.0"}`)

	t.Run("should accept explicit directory entries for allowed lib and assets trees", func(t *testing.T) {
		raw := buildTestZip(t, []zipEntry{
			{name: "lib/", mode: fs.ModeDir | 0755},
			{name: "lib/sub/", mode: fs.ModeDir | 0755},
			{name: "assets/", mode: fs.ModeDir | 0755},
			{name: "manifest.json", data: validManifest},
			{name: "lib/sub/util.lua", data: []byte("return 1")},
			{name: "assets/app.js", data: []byte("console.log(1)")},
		})
		pkg, err := domain.ParseExtensionArchive(raw)
		if err != nil {
			t.Fatalf("\nwanted:\nvalid archive with allowed dir entries\ngot:\n%v", err)
		}
		if len(pkg.Files) != 3 {
			t.Fatalf("\nwanted:\n3 regular files\ngot:\n%d", len(pkg.Files))
		}
	})

	t.Run("should reject symlinks and unsafe or disallowed paths", func(t *testing.T) {
		cases := []struct {
			name    string
			entries []zipEntry
		}{
			{
				name: "symlink entry",
				entries: []zipEntry{
					{name: "manifest.json", data: validManifest},
					{name: "assets/link", data: []byte("/etc/passwd"), mode: fs.ModeSymlink | 0777},
				},
			},
			{
				name: "absolute path",
				entries: []zipEntry{
					{name: "manifest.json", data: validManifest},
					{name: "/assets/a.txt", data: []byte("x")},
				},
			},
			{
				name: "parent directory traversal",
				entries: []zipEntry{
					{name: "manifest.json", data: validManifest},
					{name: "assets/../evil.txt", data: []byte("x")},
				},
			},
			{
				name: "leading dot segment",
				entries: []zipEntry{
					{name: "./manifest.json", data: validManifest},
				},
			},
			{
				name: "NUL byte in path",
				entries: []zipEntry{
					{name: "manifest.json", data: validManifest},
					{name: "assets/a\x00.txt", data: []byte("x")},
				},
			},
			{
				name: "backslash separator",
				entries: []zipEntry{
					{name: "manifest.json", data: validManifest},
					{name: `assets\a.txt`, data: []byte("x")},
				},
			},
			{
				name: "duplicate exact path",
				entries: []zipEntry{
					{name: "manifest.json", data: validManifest},
					{name: "assets/a.txt", data: []byte("one")},
					{name: "assets/a.txt", data: []byte("two")},
				},
			},
			{
				name: "case-insensitive path collision",
				entries: []zipEntry{
					{name: "manifest.json", data: validManifest},
					{name: "assets/App.js", data: []byte("one")},
					{name: "assets/app.js", data: []byte("two")},
				},
			},
			{
				name: "unknown top-level file",
				entries: []zipEntry{
					{name: "manifest.json", data: validManifest},
					{name: "README.md", data: []byte("hi")},
				},
			},
			{
				name: "unknown top-level directory",
				entries: []zipEntry{
					{name: "manifest.json", data: validManifest},
					{name: "src/", mode: fs.ModeDir | 0755},
				},
			},
			{
				name: "non-lua file under lib",
				entries: []zipEntry{
					{name: "manifest.json", data: validManifest},
					{name: "lib/notes.txt", data: []byte("nope")},
				},
			},
			{
				name: "file and directory prefix collision",
				entries: []zipEntry{
					{name: "manifest.json", data: validManifest},
					{name: "assets/sub", data: []byte("file")},
					{name: "assets/sub/child.txt", data: []byte("nested")},
				},
			},
		}

		for _, tc := range cases {
			raw := buildTestZip(t, tc.entries)
			_, err := domain.ParseExtensionArchive(raw)
			if !errors.Is(err, domain.ErrInvalidExtensionArchive) {
				t.Fatalf("\nwanted:\nErrInvalidExtensionArchive for %s\ngot:\n%v", tc.name, err)
			}
		}
	})

	t.Run("should reject archive with more than 256 files", func(t *testing.T) {
		entries := make([]zipEntry, 0, domain.MaxExtensionArchiveFiles+1)
		entries = append(entries, zipEntry{name: "manifest.json", data: validManifest})
		for i := 0; i < domain.MaxExtensionArchiveFiles; i++ {
			entries = append(entries, zipEntry{
				name: fmt.Sprintf("assets/f%03d.txt", i),
				data: []byte("x"),
			})
		}
		raw := buildTestZip(t, entries)
		_, err := domain.ParseExtensionArchive(raw)
		if !errors.Is(err, domain.ErrInvalidExtensionArchive) {
			t.Fatalf("\nwanted:\nErrInvalidExtensionArchive for >256 files\ngot:\n%v", err)
		}
	})

	t.Run("should reject archive with single file exceeding 10 MiB", func(t *testing.T) {
		oversized := bytes.Repeat([]byte("A"), domain.MaxExtensionArchiveFileBytes+1)
		raw := buildTestZip(t, []zipEntry{
			{name: "manifest.json", data: validManifest},
			{name: "assets/big.bin", data: oversized, method: zip.Deflate},
		})
		_, err := domain.ParseExtensionArchive(raw)
		if !errors.Is(err, domain.ErrExtensionArchiveTooLarge) {
			t.Fatalf("\nwanted:\nErrExtensionArchiveTooLarge for >10 MiB file\ngot:\n%v", err)
		}
	})

	t.Run("should reject archive exceeding 25 MiB total uncompressed bytes", func(t *testing.T) {
		chunk := bytes.Repeat([]byte("Z"), 9<<20) // 9 MiB each -> 3 * 9 = 27 MiB > 25 MiB (highly compressible zip bomb)
		raw := buildTestZip(t, []zipEntry{
			{name: "manifest.json", data: validManifest},
			{name: "assets/p1.bin", data: chunk, method: zip.Deflate},
			{name: "assets/p2.bin", data: chunk, method: zip.Deflate},
			{name: "assets/p3.bin", data: chunk, method: zip.Deflate},
		})
		_, err := domain.ParseExtensionArchive(raw)
		if !errors.Is(err, domain.ErrExtensionArchiveTooLarge) {
			t.Fatalf("\nwanted:\nErrExtensionArchiveTooLarge for >25 MiB total\ngot:\n%v", err)
		}
	})
}

func TestComputeExtensionToken(t *testing.T) {
	t.Parallel()

	t.Run("should match exact sha256 specification with sorted deduplicated permissions", func(t *testing.T) {
		digest := strings.Repeat("a", 64)
		perms := []domain.ExtensionPermission{
			domain.PermissionTrafficRead,
			domain.PermissionHooksRead,
			domain.PermissionTrafficRead,
			domain.PermissionNetwork,
		}

		// Independent computation from spec:
		// sha256("marasi-rig-token-v1\n" || digest || "\n" || sorted_granted_permissions)
		h := sha256.New()
		h.Write([]byte("marasi-rig-token-v1\n"))
		h.Write([]byte(digest))
		h.Write([]byte("\n"))
		h.Write([]byte("hooks:read,network,traffic:read"))
		want := hex.EncodeToString(h.Sum(nil))

		got := domain.ComputeExtensionToken(digest, perms)
		if got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}

		// Same permissions in another order produce the identical token.
		gotOrdered := domain.ComputeExtensionToken(digest, []domain.ExtensionPermission{
			domain.PermissionHooksRead,
			domain.PermissionNetwork,
			domain.PermissionTrafficRead,
		})
		if gotOrdered != want {
			t.Fatalf("\nwanted:\n%s for sorted permissions\ngot:\n%s", want, gotOrdered)
		}

		// Empty vs nil permissions match identically.
		hEmpty := sha256.New()
		hEmpty.Write([]byte("marasi-rig-token-v1\n"))
		hEmpty.Write([]byte(digest))
		hEmpty.Write([]byte("\n"))
		wantEmpty := hex.EncodeToString(hEmpty.Sum(nil))
		if gotNil := domain.ComputeExtensionToken(digest, nil); gotNil != wantEmpty {
			t.Fatalf("\nwanted:\n%s for nil permissions\ngot:\n%s", wantEmpty, gotNil)
		}
		if gotEmpty := domain.ComputeExtensionToken(digest, []domain.ExtensionPermission{}); gotEmpty != wantEmpty {
			t.Fatalf("\nwanted:\n%s for empty permissions\ngot:\n%s", wantEmpty, gotEmpty)
		}

		// Changing digest or granted permissions changes the token.
		otherDigest := strings.Repeat("b", 64)
		if domain.ComputeExtensionToken(otherDigest, perms) == got {
			t.Fatal("\nwanted:\ndifferent token for different digest\ngot:\nsame token")
		}
		if domain.ComputeExtensionToken(digest, []domain.ExtensionPermission{domain.PermissionHooksRead}) == got {
			t.Fatal("\nwanted:\ndifferent token for different granted permissions\ngot:\nsame token")
		}
	})
}

func TestExtensionPermissionCatalog(t *testing.T) {
	t.Parallel()

	wantKeys := []domain.ExtensionPermission{
		"hooks:read",
		"hooks:write",
		"traffic:read",
		"traffic:write",
		"logbook:read",
		"logbook:write",
		"launchpad:read",
		"launchpad:write",
		"scope:read",
		"scope:write",
		"waypoints:read",
		"waypoints:write",
		"network",
		"ui:navigate",
	}

	catalog := domain.ExtensionPermissionCatalog()
	if len(catalog) != 14 {
		t.Fatalf("\nwanted:\n14 permissions in catalog\ngot:\n%d", len(catalog))
	}

	seen := make(map[domain.ExtensionPermission]domain.ExtensionPermissionInfo, len(catalog))
	for _, info := range catalog {
		if _, dup := seen[info.Key]; dup {
			t.Fatalf("\nwanted:\nunique permission keys\ngot:\nduplicate %q", info.Key)
		}
		seen[info.Key] = info

		if strings.TrimSpace(info.Category) == "" {
			t.Errorf("permission %q: wanted non-empty category, got %q", info.Key, info.Category)
		}
		if strings.TrimSpace(info.Description) == "" {
			t.Errorf("permission %q: wanted non-empty description, got %q", info.Key, info.Description)
		}

		wantExfil := info.Key == "hooks:write" || info.Key == "network"
		if info.ExfiltrationWarning != wantExfil {
			t.Errorf("permission %q: wanted exfiltration_warning=%v, got %v", info.Key, wantExfil, info.ExfiltrationWarning)
		}

		looked, ok := domain.LookupExtensionPermission(info.Key)
		if !ok || looked != info {
			t.Errorf("LookupExtensionPermission(%q): wanted (%+v, true), got (%+v, %v)", info.Key, info, looked, ok)
		}
	}

	for _, key := range wantKeys {
		if !domain.ValidExtensionPermission(key) {
			t.Errorf("\nwanted:\nValidExtensionPermission(%q) == true\ngot:\nfalse", key)
		}
		if _, ok := seen[key]; !ok {
			t.Errorf("\nwanted:\n%q in ExtensionPermissionCatalog\ngot:\nmissing", key)
		}
	}

	for _, legacy := range []domain.ExtensionPermission{"hooks:observe", "hooks:modify", "hooks:drop", "hooks:skip"} {
		if domain.ValidExtensionPermission(legacy) {
			t.Errorf("\nwanted:\nValidExtensionPermission(%q) == false\ngot:\ntrue", legacy)
		}
		if _, ok := domain.LookupExtensionPermission(legacy); ok {
			t.Errorf("\nwanted:\nLookupExtensionPermission(%q) == false\ngot:\ntrue", legacy)
		}

		rawArchive := buildTestZip(t, []zipEntry{
			{name: "manifest.json", data: []byte(fmt.Sprintf(`{"id":"tfkr/old","name":"Old","version":"1.0.0","permissions":[%q]}`, legacy))},
		})
		if _, err := domain.ParseExtensionArchive(rawArchive); !errors.Is(err, domain.ErrInvalidExtensionManifest) {
			t.Errorf("archive with %q: wanted ErrInvalidExtensionManifest, got %v", legacy, err)
		}
	}

	// Mutating the returned slice must not corrupt subsequent calls.
	catalog[0].Category = "mutated"
	if fresh := domain.ExtensionPermissionCatalog(); fresh[0].Category == "mutated" {
		t.Fatal("\nwanted:\nExtensionPermissionCatalog to return a fresh copy\ngot:\nshared slice mutated")
	}

	// Verify JSON serialization shape includes exfiltration_warning even when false.
	raw, err := json.Marshal(domain.ExtensionPermissionCatalog())
	if err != nil {
		t.Fatalf("marshalling permission catalog: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshalling permission catalog: %v", err)
	}
	for _, entry := range decoded {
		for _, field := range []string{"key", "category", "description", "exfiltration_warning"} {
			if _, ok := entry[field]; !ok {
				t.Errorf("permission JSON %v: missing field %q", entry, field)
			}
		}
	}
}

func TestValidateExtensionRouteName(t *testing.T) {
	t.Parallel()

	t.Run("should accept valid extension route names", func(t *testing.T) {
		valid := []string{
			"a",
			"Z",
			"0",
			"scan",
			"Scan_Pair.v2-beta",
			"A" + strings.Repeat("._-9", 15) + "xyz",
			strings.Repeat("a", 64),
		}
		for _, name := range valid {
			if err := domain.ValidateExtensionRouteName(name); err != nil {
				t.Errorf("\nwanted:\nvalid route name %q\ngot:\n%v", name, err)
			}
		}
	})

	t.Run("should reject invalid extension route names", func(t *testing.T) {
		invalid := []string{
			"",
			"-scan",
			".scan",
			"_scan",
			"scan/sub",
			"scan name",
			"scan:1",
			" scan",
			"scan ",
			"scan\n",
			"scan$1",
			strings.Repeat("a", 65),
		}
		for _, name := range invalid {
			err := domain.ValidateExtensionRouteName(name)
			if !errors.Is(err, domain.ErrInvalidRouteName) {
				t.Errorf("\nwanted:\nErrInvalidRouteName for %q\ngot:\n%v", name, err)
			}

			// index.json must also reject invalid route names.
			indexRaw, marshalErr := json.Marshal(map[string]any{
				"routes": map[string]any{name: map[string]any{}},
			})
			if marshalErr != nil {
				t.Fatalf("marshalling index: %v", marshalErr)
			}
			if _, idxErr := domain.ParseExtensionIndex(indexRaw); !errors.Is(idxErr, domain.ErrInvalidExtensionIndex) {
				t.Errorf("ParseExtensionIndex(%q): wanted ErrInvalidExtensionIndex, got %v", name, idxErr)
			}
		}
	})
}

func TestExtensionValidationDiagnosticJSON(t *testing.T) {
	t.Parallel()

	withPos := domain.ExtensionValidationDiagnostic{
		File:    "hooks.lua",
		Line:    12,
		Column:  5,
		Code:    "lua_string_stdlib",
		Message: "use marasi.strings instead of Lua string library",
	}
	raw, err := json.Marshal(withPos)
	if err != nil {
		t.Fatalf("marshalling diagnostic: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshalling diagnostic: %v", err)
	}
	if got["file"] != "hooks.lua" || got["line"] != float64(12) || got["column"] != float64(5) ||
		got["code"] != "lua_string_stdlib" || got["message"] != "use marasi.strings instead of Lua string library" {
		t.Fatalf("\nwanted:\nstructured diagnostic fields\ngot:\n%v", got)
	}

	withoutPos := domain.ExtensionValidationDiagnostic{
		File:    "manifest.json",
		Code:    "invalid_manifest",
		Message: "missing id",
	}
	rawNoPos, err := json.Marshal(withoutPos)
	if err != nil {
		t.Fatalf("marshalling diagnostic without position: %v", err)
	}
	var gotNoPos map[string]any
	if err := json.Unmarshal(rawNoPos, &gotNoPos); err != nil {
		t.Fatalf("unmarshalling diagnostic without position: %v", err)
	}
	if _, hasLine := gotNoPos["line"]; hasLine {
		t.Errorf("\nwanted:\nline omitted when zero\ngot:\n%v", gotNoPos)
	}
	if _, hasCol := gotNoPos["column"]; hasCol {
		t.Errorf("\nwanted:\ncolumn omitted when zero\ngot:\n%v", gotNoPos)
	}

	res := domain.ExtensionValidationResult{
		Valid:    false,
		Errors:   []domain.ExtensionValidationDiagnostic{withoutPos},
		Warnings: []domain.ExtensionValidationDiagnostic{withPos},
	}
	resRaw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshalling validation result: %v", err)
	}
	var resMap map[string]any
	if err := json.Unmarshal(resRaw, &resMap); err != nil {
		t.Fatalf("unmarshalling validation result: %v", err)
	}
	if resMap["valid"] != false {
		t.Fatalf("\nwanted:\nvalid=false\ngot:\n%v", resMap)
	}
	if _, ok := resMap["errors"].([]any); !ok {
		t.Fatalf("\nwanted:\nerrors array\ngot:\n%T", resMap["errors"])
	}
	if _, ok := resMap["warnings"].([]any); !ok {
		t.Fatalf("\nwanted:\nwarnings array\ngot:\n%T", resMap["warnings"])
	}
}

func TestCanonicalHooksActionTargetsAndStructuredIndex(t *testing.T) {
	t.Parallel()

	t.Run("should expose canonical hook names and action targets", func(t *testing.T) {
		wantHooks := []domain.ExtensionHook{
			domain.ExtensionHookRequest,
			domain.ExtensionHookResponse,
			domain.ExtensionHookWSMessage,
			domain.ExtensionHookStreamMessage,
		}
		gotHooks := domain.CanonicalExtensionHooks()
		if !slices.Equal(gotHooks, wantHooks) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantHooks, gotHooks)
		}
		for _, h := range wantHooks {
			if !domain.ValidExtensionHook(h) {
				t.Errorf("\nwanted:\n%q to be a valid canonical hook\ngot:\nfalse", h)
			}
		}
		for _, bad := range []domain.ExtensionHook{"", "processRequest", "startup", "interceptRequest", "request "} {
			if domain.ValidExtensionHook(bad) {
				t.Errorf("\nwanted:\n%q rejected as non-canonical hook\ngot:\ntrue", bad)
			}
		}

		wantTargets := []domain.ExtensionActionTarget{
			domain.ExtensionActionOnPair,
			domain.ExtensionActionOnFinding,
			domain.ExtensionActionOnTestCase,
			domain.ExtensionActionOnProject,
		}
		gotTargets := domain.ExtensionActionTargets()
		if !slices.Equal(gotTargets, wantTargets) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantTargets, gotTargets)
		}
	})

	t.Run("should parse structured route metadata in index.json and reject unknown route keys or null entries", func(t *testing.T) {
		idx, err := domain.ParseExtensionIndex([]byte(`{
			"hooks": ["request", "response"],
			"routes": {
				"list": {"readonly": true, "description": "List findings"},
				"mutate": {}
			}
		}`))
		if err != nil {
			t.Fatalf("ParseExtensionIndex failed: %v", err)
		}
		if len(idx.Hooks) != 2 {
			t.Fatalf("\nwanted:\n2 hooks\ngot:\n%v", idx.Hooks)
		}
		listRoute, ok := idx.Routes["list"]
		if !ok || !listRoute.ReadOnly || listRoute.Description != "List findings" {
			t.Fatalf("\nwanted:\nlist route readonly=true description='List findings'\ngot:\n%+v ok=%v", listRoute, ok)
		}
		mutRoute, ok := idx.Routes["mutate"]
		if !ok || mutRoute.ReadOnly || mutRoute.Description != "" {
			t.Fatalf("\nwanted:\nmutate route readonly=false description=''\ngot:\n%+v ok=%v", mutRoute, ok)
		}

		for _, bad := range []string{
			`{"hooks": null}`,
			`{"hooks": ["processRequest"]}`,
			`{"routes": null}`,
			`{"routes": {"list": null}}`,
			`{"routes": {"list": {"readonly": true, "extra": 1}}}`,
			`{"routes": {"list": {"readonly": "yes"}}}`,
		} {
			if _, err := domain.ParseExtensionIndex([]byte(bad)); !errors.Is(err, domain.ErrInvalidExtensionIndex) {
				t.Errorf("ParseExtensionIndex(%s): wanted ErrInvalidExtensionIndex, got %v", bad, err)
			}
		}
	})

	t.Run("should provide valid draft 2020-12 JSON schemas for manifest and index", func(t *testing.T) {
		manifestSchema := domain.ExtensionManifestSchema()
		if manifestSchema["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
			t.Fatalf("\nwanted:\ndraft 2020-12 $schema for manifest\ngot:\n%v", manifestSchema["$schema"])
		}
		if manifestSchema["type"] != "object" || manifestSchema["additionalProperties"] != false {
			t.Fatalf("\nwanted:\nstrict object manifest schema\ngot:\n%v", manifestSchema)
		}

		indexSchema := domain.ExtensionIndexSchema()
		if indexSchema["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
			t.Fatalf("\nwanted:\ndraft 2020-12 $schema for index\ngot:\n%v", indexSchema["$schema"])
		}
		if indexSchema["type"] != "object" || indexSchema["additionalProperties"] != false {
			t.Fatalf("\nwanted:\nstrict object index schema\ngot:\n%v", indexSchema)
		}
	})
}
