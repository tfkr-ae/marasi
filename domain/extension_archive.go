package domain

import (
	"archive/zip"
	"bytes"
	"fmt"
	"maps"
	"slices"
)

// StoredExtensionPackageFiles validates the package embedded in a project and
// returns its files by package path, the reverse of NewStoredPackageExtension.
// stored holds all of ext's extension_files, ordered by path.
func StoredExtensionPackageFiles(ext *Extension, stored []ExtensionFile) (map[string][]byte, error) {
	files := make(map[string][]byte, len(stored)+4)
	if _, err := EvaluateStoredExtensionPackage(ext, func(yield func(ExtensionFile) error) error {
		for _, file := range stored {
			if err := yield(file); err != nil {
				return err
			}
			files[file.Path] = file.Content
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for path, content := range map[string]*string{
		"manifest.json": ext.ManifestJSON,
		"index.json":    ext.IndexJSON,
		"hooks.lua":     ext.HooksLua,
		"routes.lua":    ext.RoutesLua,
	} {
		if content != nil {
			files[path] = []byte(*content)
		}
	}
	return files, nil
}

// BuildExtensionArchive writes files as a .marasi-ext archive. The same files
// always give the same bytes.
func BuildExtensionArchive(files map[string][]byte) ([]byte, error) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, path := range slices.Sorted(maps.Keys(files)) {
		entry, err := writer.Create(path)
		if err != nil {
			return nil, fmt.Errorf("creating archive entry %q: %w", path, err)
		}
		if _, err := entry.Write(files[path]); err != nil {
			return nil, fmt.Errorf("writing archive entry %q: %w", path, err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("closing extension archive: %w", err)
	}
	if archive.Len() > MaxExtensionArchiveUploadBytes {
		return nil, fmt.Errorf("%w: archive exceeds %d bytes", ErrExtensionArchiveTooLarge, MaxExtensionArchiveUploadBytes)
	}
	return archive.Bytes(), nil
}
