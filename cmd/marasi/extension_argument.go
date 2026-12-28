package main

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

// extensionArgument is a command's EXTENSION argument. Exactly one field is
// set.
type extensionArgument struct {
	installationID string
	packageID      string
}

// parseExtensionArgument reads raw as an installation UUID or a package ID
// without asking the service. The forms never overlap: only a package ID
// contains a slash.
func parseExtensionArgument(raw string) (extensionArgument, error) {
	if id, err := uuid.Parse(raw); err == nil {
		return extensionArgument{installationID: id.String()}, nil
	}
	if err := domain.ValidatePackageID(raw); err != nil {
		return extensionArgument{}, fmt.Errorf("invalid extension %q: expected an installation UUID or a package ID such as tfkr/archive", raw)
	}
	return extensionArgument{packageID: raw}, nil
}

// resolveExtensionID returns the installation UUID raw names. A UUID is
// returned without a request, so it can name a removed copy. A package ID is
// looked up among the open project's installed extensions.
func resolveExtensionID(cmd *cobra.Command, raw string) (string, error) {
	argument, err := parseExtensionArgument(raw)
	if err != nil {
		return "", err
	}
	if argument.installationID != "" {
		return argument.installationID, nil
	}
	body, err := runControlRequest(cmd, http.MethodGet, "/extensions", "finding extension", nil)
	if err != nil {
		return "", err
	}
	var response struct {
		Items []struct {
			ID        string                `json:"id"`
			PackageID string                `json:"package_id"`
			State     domain.ExtensionState `json:"state"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return "", fmt.Errorf("decoding extension list: %w", err)
	}
	var found string
	removed := false
	for _, item := range response.Items {
		switch {
		case item.PackageID != argument.packageID:
		case item.State == domain.ExtensionStateRemoved:
			removed = true
		case found != "":
			// A project file from elsewhere can hold two, so never guess.
			return "", fmt.Errorf("more than one installed extension has package id %q; name it by installation UUID from marasi extension list", raw)
		default:
			found = item.ID
		}
	}
	if found != "" {
		return found, nil
	}
	if removed {
		return "", fmt.Errorf("extension %q is not installed; name its removed copy by installation UUID from marasi extension list", raw)
	}
	return "", fmt.Errorf("no installed extension has package id %q; run marasi extension list to see them", raw)
}

// extensionPath returns the control API path of the extension raw names, with
// suffix after its installation UUID.
func extensionPath(cmd *cobra.Command, raw, suffix string) (string, error) {
	id, err := resolveExtensionID(cmd, raw)
	if err != nil {
		return "", err
	}
	return "/extensions/" + id + suffix, nil
}

// resolveExtensionPackageID returns the package ID raw names. A package ID is
// returned without a request, so it can name a package this project does not
// have.
func resolveExtensionPackageID(cmd *cobra.Command, raw string) (string, error) {
	argument, err := parseExtensionArgument(raw)
	if err != nil {
		return "", err
	}
	if argument.packageID != "" {
		return argument.packageID, nil
	}
	body, err := runControlRequest(cmd, http.MethodGet, "/extensions/"+argument.installationID, "finding extension", nil)
	if err != nil {
		return "", err
	}
	var detail struct {
		PackageID string `json:"package_id"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		return "", fmt.Errorf("decoding extension: %w", err)
	}
	if err := domain.ValidatePackageID(detail.PackageID); err != nil {
		return "", fmt.Errorf("reading package id of extension %s: %w", argument.installationID, err)
	}
	return detail.PackageID, nil
}
