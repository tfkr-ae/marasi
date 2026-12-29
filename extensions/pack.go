package extensions

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/tfkr-ae/marasi/domain"
)

// PackedExtension is an extension package built from a folder.
type PackedExtension struct {
	Package *domain.ExtensionPackage
	// Archive is the package as .marasi-ext bytes, ready to write or install.
	Archive []byte
	// Warnings holds what validation found that does not stop the package.
	Warnings []domain.ExtensionValidationDiagnostic
}

// PackError reports a folder that does not make a valid extension package.
type PackError struct {
	Errors   []domain.ExtensionValidationDiagnostic
	Warnings []domain.ExtensionValidationDiagnostic
}

// Error lists every error and warning on its own line. The warnings are
// included because they often explain an error.
func (e *PackError) Error() string {
	var b strings.Builder
	b.WriteString("invalid rig package")
	for _, diag := range e.Errors {
		b.WriteString("\n" + FormatDiagnostic("error", diag))
	}
	for _, diag := range e.Warnings {
		b.WriteString("\n" + FormatDiagnostic("warning", diag))
	}
	return b.String()
}

// FormatDiagnostic writes diag as "file:line:column: severity: message
// (code)", leaving out the parts of the position it does not have.
func FormatDiagnostic(severity string, diag domain.ExtensionValidationDiagnostic) string {
	var b strings.Builder
	if diag.File != "" {
		b.WriteString(diag.File)
		if diag.Line > 0 {
			fmt.Fprintf(&b, ":%d", diag.Line)
			if diag.Column > 0 {
				fmt.Fprintf(&b, ":%d", diag.Column)
			}
		}
		b.WriteString(": ")
	}
	fmt.Fprintf(&b, "%s: %s (%s)", severity, diag.Message, diag.Code)
	return b.String()
}

// PackFolder builds an extension package from the folder dir without changing
// it. The static index is generated from the evaluated modules, and any
// index.json in the folder is ignored. Files that do not belong in a package
// are left out. The same files always give the same archive bytes.
//
// It returns a *PackError when the folder is not a valid package for apiLevel.
func PackFolder(ctx context.Context, dir string, apiLevel int) (*PackedExtension, error) {
	files, unpackable, err := readPackageFolder(ctx, os.DirFS(dir))
	if err != nil {
		return nil, fmt.Errorf("reading rig folder %s: %w", dir, err)
	}
	return packFilesWithDiagnostics(ctx, files, unpackable, apiLevel)
}

// PackFiles builds a validated rig package from an in-memory file map. Any
// caller-supplied index.json is ignored and regenerated from the evaluated
// hooks.lua and routes.lua exports. The canonical digest and archive bytes are
// computed over the resulting file set including the generated index.json.
func PackFiles(ctx context.Context, files map[string][]byte, apiLevel int) (*PackedExtension, error) {
	cleaned := make(map[string][]byte, len(files))
	for name, content := range files {
		if name == "index.json" {
			continue
		}
		cleaned[name] = content
	}
	return packFilesWithDiagnostics(ctx, cleaned, nil, apiLevel)
}

func packFilesWithDiagnostics(ctx context.Context, files map[string][]byte, extraErrors []domain.ExtensionValidationDiagnostic, apiLevel int) (*PackedExtension, error) {
	result := ValidateExtensionPackage(ctx, files, apiLevel)
	// An abandoned evaluation reports a timeout that is not the author's.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if errs := append(extraErrors, result.Errors...); len(errs) > 0 {
		sortDiagnostics(errs)
		return nil, &PackError{Errors: errs, Warnings: result.Warnings}
	}
	if result.Index != nil {
		index, err := json.Marshal(result.Index)
		if err != nil {
			return nil, fmt.Errorf("encoding index.json: %w", err)
		}
		files["index.json"] = index
	}
	// The generated index counts towards the package limits and the digest.
	pkg, err := domain.ValidateExtensionPackageFiles(files)
	if err != nil {
		return nil, err
	}
	archive, err := domain.BuildExtensionArchive(files)
	if err != nil {
		return nil, err
	}
	return &PackedExtension{Package: pkg, Archive: archive, Warnings: result.Warnings}, nil
}

// readPackageFolder reads the files in folder that belong in a package, apart
// from index.json. Hidden files are left out: they come from the operating
// system, editors and version control. A symbolic link or other special file
// where a package file belongs is reported rather than followed, so a folder
// from elsewhere cannot pull in files from outside it.
func readPackageFolder(ctx context.Context, folder fs.FS) (map[string][]byte, []domain.ExtensionValidationDiagnostic, error) {
	files := map[string][]byte{}
	var unpackable []domain.ExtensionValidationDiagnostic
	err := walkPackageFolder(ctx, folder, func(name string, entry fs.DirEntry) error {
		if !entry.Type().IsRegular() {
			unpackable = append(unpackable, domain.ExtensionValidationDiagnostic{
				File:    name,
				Code:    "not_a_regular_file",
				Message: "a package takes only regular files and folders; replace this link or special file with a copy",
			})
			return nil
		}
		content, err := readPackageFile(folder, name)
		if err != nil {
			return err
		}
		files[name] = content
		return nil
	})
	return files, unpackable, err
}

// FolderState identifies the files that PackFolder would read from the folder
// dir, by name, size and modification time. It changes when one of them is
// saved, added or removed, and reads no file's content.
func FolderState(ctx context.Context, dir string) (string, error) {
	var state strings.Builder
	err := walkPackageFolder(ctx, os.DirFS(dir), func(name string, entry fs.DirEntry) error {
		info, err := entry.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(&state, "%q %d %d %s\n", name, info.Size(), info.ModTime().UnixNano(), info.Mode().Type())
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("reading rig folder %s: %w", dir, err)
	}
	return state.String(), nil
}

// walkPackageFolder calls visit for every file in folder that belongs in a
// package, apart from index.json, and for every link or other special file
// where one belongs.
func walkPackageFolder(ctx context.Context, folder fs.FS, visit func(name string, entry fs.DirEntry) error) error {
	return fs.WalkDir(folder, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		hidden := strings.HasPrefix(path.Base(name), ".")
		moduleOrAssetFolder := name == "lib" || name == "assets"
		if entry.IsDir() {
			if hidden || (!strings.Contains(name, "/") && !moduleOrAssetFolder) {
				return fs.SkipDir
			}
			return nil
		}
		if hidden || name == "index.json" {
			return nil
		}
		if !entry.Type().IsRegular() {
			if moduleOrAssetFolder || domain.ValidateExtensionPackagePath(name) == nil || linksToFolder(folder, name) {
				return visit(name, entry)
			}
			return nil
		}
		if domain.ValidateExtensionPackagePath(name) != nil {
			return nil
		}
		return visit(name, entry)
	})
}

// linksToFolder reports whether name, a link under lib/, leads to a folder,
// whose modules would otherwise go missing without a word.
func linksToFolder(folder fs.FS, name string) bool {
	if !strings.HasPrefix(name, "lib/") {
		return false
	}
	info, err := fs.Stat(folder, name)
	return err == nil && info.IsDir()
}

// readPackageFile reads one byte past the file size limit at most, which is
// enough for validation to report the file as too large.
func readPackageFile(folder fs.FS, name string) ([]byte, error) {
	file, err := folder.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, domain.MaxExtensionArchiveFileBytes+1))
}
