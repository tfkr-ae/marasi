package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/service"
)

var extensionPackOutput string

func init() {
	extensionPackCmd.Flags().StringVarP(&extensionPackOutput, "output", "o", "", "Write the package to this file, replacing it if it exists (default <author>-<name>.marasi-ext beside DIR)")
	extensionCmd.AddCommand(extensionPackCmd)
}

var extensionPackCmd = &cobra.Command{
	Use:   "pack [DIR]",
	Short: "Build an extension package from a folder",
	Long: `Build a .marasi-ext extension package from the folder DIR, which defaults to
the current directory. It needs no running service instance, and it never
changes the folder.

A package takes these files, and everything else, such as a README or a UI's
source folder, is left out without an error:

  manifest.json   the package ID, name, version, and permissions (required)
  hooks.lua       hooks
  routes.lua      extension routes
  lib/**/*.lua    modules loaded with require
  assets/**       any other files, such as a built UI

Hidden files, whose names start with a dot, are left out too. A symbolic link
where one of these files belongs is an error.

index.json is generated from what hooks.lua and routes.lua export, and an
index.json in the folder is ignored. HTML, JavaScript, and CSS are
never bundled or changed: build a UI into assets/ first. Packing the same
files again gives the same package digest.

Errors and warnings are printed with their file and line. Any error exits
non-zero and writes no package; warnings do not stop it.

The path of the package is written to stdout, and warnings and the package
digest to stderr. --json prints one object with path, package_id, version,
digest, and warnings.`,
	Example: `  marasi extension pack ./my-extension
  marasi extension pack --output /tmp/my-extension.marasi-ext
  marasi extension install --file "$(marasi extension pack ./my-extension)"`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dir := "."
		if len(args) == 1 {
			dir = args[0]
		}
		outputSet := cmd.Flags().Changed("output")
		if outputSet && extensionPackOutput == "" {
			return errors.New("extension pack requires a file name for --output")
		}
		packed, err := extensions.PackFolder(cmd.Context(), dir, service.APILevel)
		if err != nil {
			return fmt.Errorf("packing extension: %w", err)
		}
		manifest := packed.Package.Manifest

		output := extensionPackOutput
		if !outputSet {
			folder, err := filepath.Abs(dir)
			if err != nil {
				return fmt.Errorf("resolving extension folder: %w", err)
			}
			output = filepath.Join(filepath.Dir(folder), strings.ReplaceAll(manifest.ID, "/", "-")+".marasi-ext")
		}
		output, err = filepath.Abs(output)
		if err != nil {
			return fmt.Errorf("resolving package path: %w", err)
		}
		inside, err := insideFolder(output, dir)
		if err != nil {
			return fmt.Errorf("checking package path: %w", err)
		}
		if inside {
			return fmt.Errorf("%s is inside the extension folder; pass --output with a path outside it", output)
		}
		if err := replaceFile(output, packed.Archive); err != nil {
			return fmt.Errorf("writing extension package: %w", err)
		}

		if jsonOutput {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Path      string                                 `json:"path"`
				PackageID string                                 `json:"package_id"`
				Version   string                                 `json:"version"`
				Digest    string                                 `json:"digest"`
				Warnings  []domain.ExtensionValidationDiagnostic `json:"warnings"`
			}{output, manifest.ID, manifest.Version, packed.Package.Digest, packed.Warnings})
		}
		for _, warning := range packed.Warnings {
			if _, err := fmt.Fprintln(cmd.ErrOrStderr(), extensions.FormatDiagnostic("warning", warning)); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "packed %s %s (digest %s)\n", manifest.ID, manifest.Version, packed.Package.Digest); err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), output)
		return err
	},
}

// insideFolder reports whether the file at the absolute path would be written
// in folder or below it. It compares the folders themselves, not their names,
// so links and case-insensitive file systems cannot hide a match.
func insideFolder(path, folder string) (bool, error) {
	target, err := os.Stat(folder)
	if err != nil {
		return false, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	for {
		info, err := os.Stat(parent)
		if err != nil {
			return false, err
		}
		if os.SameFile(info, target) {
			return true, nil
		}
		next := filepath.Dir(parent)
		if next == parent {
			return false, nil
		}
		parent = next
	}
}
