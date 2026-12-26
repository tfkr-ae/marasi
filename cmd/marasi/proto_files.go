package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// protoFileUpload is a .proto file proto add sends: the path imports name
// it by, and its contents.
type protoFileUpload struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// readProtoFiles reads the .proto files that args name, so their contents
// can be uploaded to a remote instance. A directory gives every .proto file
// under it, by its path inside the directory. A file gives its path from
// the working directory, as protoc names it with no -I, or its name when it
// lies outside the working directory. Two files with the same path are
// refused, since an import could not tell them apart.
func readProtoFiles(args []string) ([]protoFileUpload, error) {
	workDir, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("reading the working directory: %w", err)
	}
	var files []protoFileUpload
	from := map[string]string{}
	add := func(name, source string) error {
		if earlier, ok := from[name]; ok {
			return fmt.Errorf("%s and %s are both %s", earlier, source, name)
		}
		content, err := os.ReadFile(source)
		if err != nil {
			return fmt.Errorf("reading .proto file: %w", err)
		}
		from[name] = source
		files = append(files, protoFileUpload{Path: name, Content: string(content)})
		return nil
	}
	for _, arg := range args {
		info, err := os.Stat(arg)
		if err != nil {
			return nil, fmt.Errorf("reading .proto file: %w", err)
		}
		if !info.IsDir() {
			if err := add(protoFileName(workDir, arg), arg); err != nil {
				return nil, err
			}
			continue
		}
		// WalkDir does not follow a link, even as its root.
		root, err := filepath.EvalSymlinks(arg)
		if err != nil {
			return nil, fmt.Errorf("reading .proto directory: %w", err)
		}
		found := false
		err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".proto") {
				return err
			}
			found = true
			name, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			return add(filepath.ToSlash(name), path)
		})
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("%s holds no .proto files", arg)
		}
	}
	return files, nil
}

// protoFileName is the import path of a .proto file given on the command
// line: its path from workDir, or its name when it lies outside workDir.
func protoFileName(workDir, path string) string {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return filepath.Base(path)
	}
	// Resolve links on both sides, so /var and /private/var agree.
	if resolved, err := filepath.EvalSymlinks(filepath.Dir(absolute)); err == nil {
		absolute = filepath.Join(resolved, filepath.Base(absolute))
	}
	if resolved, err := filepath.EvalSymlinks(workDir); err == nil {
		workDir = resolved
	}
	relative, err := filepath.Rel(workDir, absolute)
	if err != nil || !filepath.IsLocal(relative) {
		return filepath.Base(path)
	}
	return filepath.ToSlash(relative)
}
