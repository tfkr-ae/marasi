package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/service"
)

const (
	// extensionWatchInterval is how often a watch looks at the folder. A save
	// is sent once the folder has not changed for one interval.
	extensionWatchInterval = 250 * time.Millisecond
	// extensionWatchProjectInterval is how often an idle watch checks that its
	// project is still open, and how long it waits to retry an instance that
	// does not answer.
	extensionWatchProjectInterval = 2 * time.Second
	extensionWatchStatusTimeout   = 10 * time.Second
)

var errWatchedProjectChanged = errors.New("the open project changed, so the watch stopped; start it again to push into the project that is open now")

// extensionWatch pushes one folder into the project that was open when it
// started.
type extensionWatch struct {
	cmd *cobra.Command
	dir string
	// pushed is the package digest of the last save that was loaded.
	pushed string
	// unanswered is the last reported failure to reach the instance.
	unanswered string
}

// watchExtension pushes and approves the folder dir, then every save in it,
// until it is interrupted or the open project changes.
func watchExtension(cmd *cobra.Command, dir string) error {
	ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	last, err := extensions.FolderState(ctx, dir)
	if err != nil {
		return err
	}
	token, err := openProjectToken(ctx)
	if err != nil {
		return err
	}
	// Every request from here on names this project, or the one that
	// --project-token asked for.
	if projectToken == "" {
		projectToken = token
	} else if projectToken != token {
		return errWatchedProjectChanged
	}
	if !jsonOutput {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "watching %s; interrupt to stop\n", dir); err != nil {
			return err
		}
	}

	watch := &extensionWatch{cmd: cmd, dir: dir}
	err = watch.run(ctx, last)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (watch *extensionWatch) run(ctx context.Context, last string) error {
	ticker := time.NewTicker(extensionWatchInterval)
	defer ticker.Stop()
	var (
		started     bool   // whether handled is set
		handled     string // the folder state that was last pushed or refused
		folderErr   string // why the last look at the folder failed
		reportedErr string // the folderErr that was reported
		retryAt     time.Time
		checkAt     time.Time
	)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}

		state, err := extensions.FolderState(ctx, watch.dir)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			// An editor can swap a file while the folder is read, so report only
			// what is still wrong at the next look.
			message := err.Error()
			if message == folderErr && message != reportedErr {
				reportedErr = message
				if err := watch.report(err); err != nil {
					return err
				}
			}
			folderErr = message
			continue
		}
		folderErr, reportedErr = "", ""
		if state != last {
			last = state
			continue
		}

		if started && state == handled {
			if time.Now().Before(checkAt) {
				continue
			}
			// Only a changed project matters here. The next save reports an
			// instance that does not answer.
			if err := watch.checkProject(ctx); errors.Is(err, errWatchedProjectChanged) {
				return err
			}
			checkAt = time.Now().Add(extensionWatchProjectInterval)
			continue
		}
		if time.Now().Before(retryAt) {
			continue
		}
		packed, packErr := extensions.PackFolder(ctx, watch.dir, service.APILevel)
		if ctx.Err() != nil {
			return nil
		}
		if after, err := extensions.FolderState(ctx, watch.dir); err != nil || after != state {
			// A save landed while packing, so packed can mix two versions.
			continue
		}
		if packErr != nil {
			started, handled = true, state
			if err := watch.report(fmt.Errorf("packing extension: %w", packErr)); err != nil {
				return err
			}
			continue
		}
		answered, err := watch.push(ctx, packed)
		if err != nil {
			return err
		}
		if answered {
			started, handled = true, state
		} else {
			retryAt = time.Now().Add(extensionWatchProjectInterval)
		}
	}
}

// push sends packed with its approval and reports the result. It returns false
// when the instance did not answer, and an error only when the watch must stop.
func (watch *extensionWatch) push(ctx context.Context, packed *extensions.PackedExtension) (bool, error) {
	if err := watch.checkProject(ctx); err != nil {
		return false, watch.unreached(ctx, err)
	}
	response, err := callInstance(ctx, http.MethodPost, "/extensions?replace=true&approve=true", "application/zip", bytes.NewReader(packed.Archive))
	if err != nil {
		return false, watch.unreached(ctx, err)
	}
	watch.unanswered = ""
	if response.StatusCode != http.StatusOK {
		if code, _ := controlRefusal(response); code == "project_changed" {
			return false, errWatchedProjectChanged
		}
		return true, watch.report(controlAPIError("pushing extension", response.Status, response.Body))
	}
	if err := writePackWarnings(watch.cmd, packed); err != nil {
		return true, err
	}
	if err := writeReplacement(watch.cmd, response.Body, "pushed"); err != nil {
		return true, err
	}
	return true, watch.writePermissions(response.Body)
}

// writePermissions names what the version in body can do: all of it on the
// watch's first push, then only what the version before it could not.
func (watch *extensionWatch) writePermissions(body []byte) error {
	var installed struct {
		Digest              string                       `json:"digest"`
		Permissions         []domain.ExtensionPermission `json:"permissions"`
		ReplacedPermissions []domain.ExtensionPermission `json:"replaced_permissions"`
	}
	if err := json.Unmarshal(body, &installed); err != nil {
		return fmt.Errorf("decoding extension: %w", err)
	}
	if installed.Digest == watch.pushed {
		return nil
	}
	label := "new permission"
	if watch.pushed == "" {
		label, installed.ReplacedPermissions = "permission", nil
	}
	watch.pushed = installed.Digest
	if jsonOutput {
		return nil
	}
	for _, permission := range installed.Permissions {
		if slices.Contains(installed.ReplacedPermissions, permission) {
			continue
		}
		if _, err := fmt.Fprintf(watch.cmd.ErrOrStderr(), "%s: %s\n", label, permission); err != nil {
			return err
		}
	}
	return nil
}

// checkProject returns errWatchedProjectChanged when the watch's project is no
// longer the open one, or another error when the instance does not say.
func (watch *extensionWatch) checkProject(ctx context.Context) error {
	token, err := openProjectToken(ctx)
	if err != nil {
		return err
	}
	if token != projectToken {
		return errWatchedProjectChanged
	}
	return nil
}

// unreached reports a failure to reach the instance once, however often the
// save is retried. It returns an error when the watch must stop.
func (watch *extensionWatch) unreached(ctx context.Context, err error) error {
	if ctx.Err() != nil || errors.Is(err, errWatchedProjectChanged) {
		return err
	}
	if err.Error() == watch.unanswered {
		return nil
	}
	watch.unanswered = err.Error()
	return watch.report(fmt.Errorf("pushing extension, will retry: %w", err))
}

// report writes a problem that does not stop the watch.
func (watch *extensionWatch) report(err error) error {
	if jsonOutput {
		return json.NewEncoder(watch.cmd.OutOrStdout()).Encode(struct {
			Error string `json:"error"`
		}{err.Error()})
	}
	_, writeErr := fmt.Fprintf(watch.cmd.ErrOrStderr(), "Error: %v\n", err)
	return writeErr
}

// openProjectToken reads the project token of the project open now.
func openProjectToken(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, extensionWatchStatusTimeout)
	defer cancel()
	response, err := callInstance(ctx, http.MethodGet, "/service/status", "", nil)
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", controlAPIError("reading service status", response.Status, response.Body)
	}
	var status struct {
		ProjectToken string `json:"project_token"`
	}
	if err := json.Unmarshal(response.Body, &status); err != nil {
		return "", fmt.Errorf("decoding service status: %w", err)
	}
	if status.ProjectToken == "" {
		return "", errors.New("the instance reports no project token; update marasi on the instance machine")
	}
	return status.ProjectToken, nil
}
