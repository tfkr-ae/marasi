package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tfkr-ae/marasi/internal/update"
)

// Install states reported by GET /update.
const (
	installIdle      = "idle"
	installRunning   = "running"
	installInstalled = "installed"
	installFailed    = "failed"
)

// installState is the install of this instance, the running one or the
// last one to finish.
type installState struct {
	State    string          `json:"state"`
	Version  string          `json:"version,omitempty"`
	Step     update.Step     `json:"step,omitempty"`
	Received *int64          `json:"received,omitempty"`
	Total    *int64          `json:"total,omitempty"`
	Error    *installError   `json:"error,omitempty"`
	progress update.Progress // last progress, copied into Received and Total
}

// installError is why an install failed; also the update.failed payload
// without instance and version.
type installError struct {
	Kind    update.Kind `json:"kind"`
	Step    update.Step `json:"step"`
	Message string      `json:"message"`
	Page    string      `json:"page,omitempty"`
}

func (s installState) snapshot() installState {
	if s.State == installRunning || s.State == installInstalled || (s.State == installFailed && s.Step != "") {
		received, total := s.progress.Received, s.progress.Total
		s.Received, s.Total = &received, &total
	}
	return s
}

// runningInstall is the install this instance runs.
type runningInstall struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// updateInstaller runs at most one install per instance. Installs run on
// its own context, not the request's: an install outlives its client
// (docs/adr/2026-10-18-service-instances-install-updates.md). Across instances the install lock in the config dir keeps it
// to one per installed build.
type updateInstaller struct {
	ctx       context.Context
	cancelAll context.CancelFunc
	wg        sync.WaitGroup

	mu      sync.Mutex
	running *runningInstall
	state   installState
	// restarting keeps installs from starting while a restart runs;
	// closed keeps them from starting once close has begun.
	restarting bool
	closed     bool
}

func newUpdateInstaller() *updateInstaller {
	ctx, cancel := context.WithCancel(context.Background())
	return &updateInstaller{ctx: ctx, cancelAll: cancel, state: installState{State: installIdle}}
}

// close cancels a running install before its swap and waits for it to end.
// No install starts after close begins.
func (in *updateInstaller) close() {
	in.mu.Lock()
	in.closed = true
	in.mu.Unlock()
	in.cancelAll()
	in.wg.Wait()
}

// holdForRestart keeps installs from starting until releaseRestart. It
// fails while an install runs.
func (in *updateInstaller) holdForRestart() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.running != nil {
		return false
	}
	in.restarting = true
	return true
}

func (in *updateInstaller) releaseRestart() {
	in.mu.Lock()
	in.restarting = false
	in.mu.Unlock()
}

func (in *updateInstaller) current() installState {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.state.snapshot()
}

// updateMachineOnly is why the update tools take no project_token.
const updateMachineOnly = "changes the installed build or the update settings, not the open project"

var _ = declareTool(routeTool[noInput, updateBody](toolSpec{
	name:   "update",
	route:  "GET /update",
	effect: toolReads,
	description: `Update status of Marasi: the installed version, its channel, the update available since the last check, and the progress of an install. It changes nothing and does not contact GitHub; check now with update_check. ` +
		`restart_required means an update is installed but the old version still runs: use service_restart.`,
}))

var _ = declareTool(routeTool[noInput, updateBody](toolSpec{
	name:           "update_check",
	route:          "POST /update/check",
	effect:         toolChanges, // it records the check for every instance
	noProjectToken: updateMachineOnly,
	description: `Check GitHub for a newer Marasi version on the update channel now, instead of using the last automatic check. It installs nothing. ` +
		`A check that failed still succeeds as a call: read last_check.error. available is null when the installed build is the latest. A development build is refused with development_build.`,
}))

var _ = declareTool(routeTool[noInput, installResponse](toolSpec{
	name:           "update_install",
	route:          "POST /update/install",
	effect:         toolDestroys, // it replaces the installed build
	noProjectToken: updateMachineOnly,
	description: `Install the available Marasi update: download it, verify its signature and replace the installed build on the instance machine. ` +
		`It returns when the install starts, not when it ends: wait with events_wait for update.installed or update.failed, or read install in update. Then run it with service_restart. ` +
		`It checks for the update itself; no_update means the installed build is the latest. joined means an install was already running.`,
}))

type updateReinstallInput struct {
	Confirm bool `json:"confirm" jsonschema:"must be true; set it only when the user accepts that an older build may replace the installed one"`
}

var _ = declareTool(routeTool[updateReinstallInput, installResponse](toolSpec{
	name:           "update_reinstall",
	route:          "POST /update/reinstall",
	effect:         toolDestroys,
	noProjectToken: updateMachineOnly,
	description: `Reinstall or downgrade Marasi: install the latest build on the update channel even when it is older than the installed one, such as to go back from nightly to release. ` +
		`Projects opened in a newer build may not open in an older one, so ask the user first. For a normal update use update_install. ` +
		`It returns when the install starts: wait with events_wait for update.installed or update.failed, then use service_restart.`,
}))

var _ = declareTool(routeTool[noInput, cancelResponse](toolSpec{
	name:           "update_cancel",
	route:          "DELETE /update/install",
	effect:         toolDestroys,
	noProjectToken: updateMachineOnly,
	description: `Cancel the Marasi update that this instance is installing; the installed build stays as it was. The result shows the install as failed, with the kind cancelled. ` +
		`Fails with no_install when none runs, and with install_not_cancellable once the new build is being put in place.`,
}))

type updateChannelInput struct {
	Channel update.Channel `json:"channel" enum:"release,nightly" jsonschema:"channel to follow"`
}

var _ = declareTool(routeTool[updateChannelInput, updateBody](toolSpec{
	name:           "update_channel",
	route:          "PUT /update/channel",
	effect:         toolDestroys, // it replaces the earlier choice
	noProjectToken: updateMachineOnly,
	description: `Switch the Marasi update channel to release or nightly, for every instance on the same config directory. It installs nothing: use update_install next. ` +
		`It never offers an older build, so after a switch from nightly to release the nightly stays until a newer release; update_reinstall goes back at once. Read the current channel with update.`,
}))

type updateAutoCheckInput struct {
	AutoCheck bool `json:"auto_check" jsonschema:"true enables automatic update checks on start and every 6 hours; false disables them"`
}

var _ = declareTool(routeTool[updateAutoCheckInput, updateBody](toolSpec{
	name:           "update_auto_check",
	route:          "PUT /update/auto-check",
	effect:         toolDestroys,
	noProjectToken: updateMachineOnly,
	description: `Turn automatic update checks on or off for every instance on the same config directory. ` +
		`When on, instances check GitHub on start and every 6 hours; when off, only explicit update_check calls contact GitHub. Returns the updated status.`,
}))

// addUpdateRoutes registers the update routes. They do not touch the open
// project, so they are not admitted and a project switch does not block
// them.
func addUpdateRoutes(mux *http.ServeMux, s *Server) {
	mux.HandleFunc("GET /update", s.serveUpdate)
	mux.HandleFunc("POST /update/check", s.serveUpdateCheck)
	mux.HandleFunc("POST /update/install", s.serveUpdateInstall)
	mux.HandleFunc("DELETE /update/install", s.serveUpdateCancel)
	mux.HandleFunc("PUT /update/channel", s.serveUpdateChannel)
	mux.HandleFunc("PUT /update/auto-check", s.serveUpdateAutoCheck)
	mux.HandleFunc("POST /update/reinstall", s.serveUpdateReinstall)
}

// updateBuildBody is a build on a channel.
type updateBuildBody struct {
	Version   string         `json:"version"`
	Channel   update.Channel `json:"channel"`
	Published *time.Time     `json:"published"`
	Notes     string         `json:"notes"`
	Page      string         `json:"page"`
}

func updateBuildFromCandidate(c *update.Candidate) *updateBuildBody {
	if c == nil {
		return nil
	}
	body := &updateBuildBody{Version: c.Build.Version, Channel: c.Channel, Notes: c.Notes, Page: c.Page}
	if !c.Build.Published.IsZero() {
		published := c.Build.Published.UTC()
		body.Published = &published
	}
	return body
}

type updateCheckBody struct {
	At     time.Time        `json:"at"`
	Latest *updateBuildBody `json:"latest"`
	Error  *string          `json:"error"`
}

type updateInstalledBody struct {
	Version string          `json:"version"`
	Channel *update.Channel `json:"channel"`
}

// updateBody is the GET /update response.
type updateBody struct {
	Installed       updateInstalledBody `json:"installed"`
	Development     bool                `json:"development"`
	Channel         *update.Channel     `json:"channel"`
	AutoCheck       bool                `json:"auto_check"`
	LastCheck       *updateCheckBody    `json:"last_check"`
	Available       *updateBuildBody    `json:"available"`
	Install         installState        `json:"install"`
	RestartRequired bool                `json:"restart_required"`
	InstallPath     string              `json:"install_path"`
}

func (s *Server) updateBody(status UpdateStatus) updateBody {
	body := updateBody{
		Installed:       updateInstalledBody{Version: status.Installed.Version},
		Development:     status.Development,
		AutoCheck:       status.AutoCheck,
		Available:       updateBuildFromCandidate(status.Available),
		Install:         s.installer.current(),
		RestartRequired: s.updates.RestartRequired(),
		InstallPath:     s.updates.InstallPath(),
	}
	if channel := s.updates.BuildChannel(); channel != "" {
		body.Installed.Channel = &channel
	}
	if status.Channel != "" {
		channel := status.Channel
		body.Channel = &channel
	}
	if last := status.LastCheck; last != nil {
		body.LastCheck = &updateCheckBody{At: last.At.UTC(), Latest: updateBuildFromCandidate(last.Latest)}
		if last.Error != "" {
			message := last.Error
			body.LastCheck.Error = &message
		}
	}
	return body
}

type updateErrorBody struct {
	Error    string `json:"error"`
	Message  string `json:"message,omitempty"`
	Instance string `json:"instance,omitempty"`
	Page     string `json:"page,omitempty"`
}

func writeUpdateError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	writeJSON(w, r, status, updateErrorBody{Error: code, Message: message})
}

// writeUpdateFailure maps an error from Updates to a response.
func writeUpdateFailure(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, update.ErrDevBuild) {
		writeUpdateError(w, r, http.StatusConflict, "development_build", "a development build does not check for or install updates")
		return
	}
	writeUpdateError(w, r, http.StatusInternalServerError, "internal_server_error", "")
}

// writeAlreadyInstalled refuses an install once one, by any instance or by
// hand, has replaced the installed build (docs/adr/2026-10-18-service-instances-install-updates.md).
func writeAlreadyInstalled(w http.ResponseWriter, r *http.Request) {
	writeUpdateError(w, r, http.StatusConflict, "already_installed", "an update is installed; restart the instance to run it")
}

// updatesReady reports whether the instance has an updates component; unit
// test servers may not.
func (s *Server) updatesReady(w http.ResponseWriter, r *http.Request) bool {
	if s.updates == nil {
		writeUpdateError(w, r, http.StatusNotImplemented, "updates_unavailable", "")
		return false
	}
	return true
}

// updatesInstallable reports whether the instance can check for and install
// updates: it has an updates component and is not a development build.
func (s *Server) updatesInstallable(w http.ResponseWriter, r *http.Request) bool {
	if !s.updatesReady(w, r) {
		return false
	}
	if s.updates.Updater() == nil {
		writeUpdateFailure(w, r, update.ErrDevBuild)
		return false
	}
	return true
}

func (s *Server) serveUpdate(w http.ResponseWriter, r *http.Request) {
	if !s.updatesReady(w, r) {
		return
	}
	status, err := s.updates.Status(r.Context())
	if err != nil {
		writeUpdateFailure(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, s.updateBody(status))
}

func (s *Server) serveUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if !s.updatesReady(w, r) {
		return
	}
	status, err := s.updates.Check(r.Context())
	if err != nil {
		writeUpdateFailure(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, s.updateBody(status))
}

func (s *Server) serveUpdateChannel(w http.ResponseWriter, r *http.Request) {
	if !s.updatesInstallable(w, r) {
		return
	}
	text, err := decodeUpdateChannel(r)
	if err != nil {
		writeUpdateError(w, r, http.StatusBadRequest, "invalid_update_request", `the body must be {"channel": "release" or "nightly"}`)
		return
	}
	channel, err := update.ParseChannel(text)
	if err != nil {
		writeUpdateError(w, r, http.StatusBadRequest, "invalid_update_request", err.Error())
		return
	}
	status, err := s.updates.SetChannel(r.Context(), channel)
	if err != nil {
		writeUpdateFailure(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, s.updateBody(status))
}

func (s *Server) serveUpdateAutoCheck(w http.ResponseWriter, r *http.Request) {
	if !s.updatesReady(w, r) {
		return
	}
	enabled, err := decodeUpdateAutoCheck(r)
	if err != nil {
		writeUpdateError(w, r, http.StatusBadRequest, "invalid_update_request", `the body must be {"auto_check": true or false}`)
		return
	}
	status, err := s.updates.SetAutoCheck(r.Context(), enabled)
	if err != nil {
		writeUpdateFailure(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, s.updateBody(status))
}

// installResponse is the POST /update/install and /update/reinstall
// response: the install that runs, and whether the request joined it.
type installResponse struct {
	Joined      bool         `json:"joined"`
	Install     installState `json:"install"`
	InstallPath string       `json:"install_path"`
}

func (s *Server) serveUpdateInstall(w http.ResponseWriter, r *http.Request) {
	if !s.updatesInstallable(w, r) {
		return
	}
	if s.joinInstall(w, r) {
		return
	}
	if s.updates.RestartRequired() {
		writeAlreadyInstalled(w, r)
		return
	}
	status, err := s.updates.Check(r.Context())
	if err != nil {
		writeUpdateFailure(w, r, err)
		return
	}
	if status.Available == nil {
		// An install that ended during the check leaves nothing available.
		if s.updates.RestartRequired() {
			writeAlreadyInstalled(w, r)
			return
		}
		if status.LastCheck != nil && status.LastCheck.Error != "" {
			writeUpdateError(w, r, http.StatusBadGateway, "check_failed", status.LastCheck.Error)
			return
		}
		writeUpdateError(w, r, http.StatusConflict, "no_update", fmt.Sprintf("%s is the latest build on the %s channel", status.Installed.Version, status.Channel))
		return
	}
	s.startInstall(w, r, *status.Available, false)
}

func (s *Server) serveUpdateReinstall(w http.ResponseWriter, r *http.Request) {
	if !s.updatesReady(w, r) {
		return
	}
	confirm, err := decodeReinstall(r)
	if err != nil {
		writeUpdateError(w, r, http.StatusBadRequest, "invalid_update_request", `the body must be {"confirm": true}`)
		return
	}
	if !confirm {
		writeUpdateError(w, r, http.StatusBadRequest, "confirmation_required", "a reinstall replaces the installed build with the latest build on its channel even when that build is older, and projects opened in a newer build may not open in it; send {\"confirm\": true}")
		return
	}
	if !s.updatesInstallable(w, r) {
		return
	}
	if s.joinInstall(w, r) {
		return
	}
	latest, err := s.updates.Latest(r.Context())
	if err != nil {
		writeUpdateError(w, r, http.StatusBadGateway, "check_failed", err.Error())
		return
	}
	if !latest.Signed() {
		writeJSON(w, r, http.StatusConflict, updateErrorBody{Error: "not_signed", Message: fmt.Sprintf("build %s is not signed, so Marasi cannot verify it; install it by hand", latest.Build.Version), Page: latest.Page})
		return
	}
	s.startInstall(w, r, latest, true)
}

// joinInstall answers with the install already running on this instance,
// if there is one.
func (s *Server) joinInstall(w http.ResponseWriter, r *http.Request) bool {
	in := s.installer
	in.mu.Lock()
	running := in.running != nil
	state := in.state.snapshot()
	in.mu.Unlock()
	if running {
		writeJSON(w, r, http.StatusAccepted, installResponse{Joined: true, Install: state, InstallPath: s.updates.InstallPath()})
	}
	return running
}

// startInstall starts installing c, or joins the install another request
// started meanwhile. reinstall allows the build this instance installed.
func (s *Server) startInstall(w http.ResponseWriter, r *http.Request, c update.Candidate, reinstall bool) {
	in := s.installer
	updater := s.updates.Updater()
	target := s.updates.InstallPath()
	in.mu.Lock()
	if in.running != nil {
		state := in.state.snapshot()
		in.mu.Unlock()
		writeJSON(w, r, http.StatusAccepted, installResponse{Joined: true, Install: state, InstallPath: target})
		return
	}
	defer in.mu.Unlock()
	if in.closed {
		writeUpdateError(w, r, http.StatusServiceUnavailable, "service_stopping", "the instance is stopping")
		return
	}
	if in.restarting {
		writeUpdateError(w, r, http.StatusConflict, "restart_in_progress", "the instance is restarting")
		return
	}
	// An install that ended since the request began replaced the installed
	// build too.
	if !reinstall && s.updates.RestartRequired() {
		writeAlreadyInstalled(w, r)
		return
	}
	if target == "" {
		writeUpdateError(w, r, http.StatusInternalServerError, "install_failed", "the installed build could not be found")
		return
	}
	if _, ok := updater.BuildAsset(c); !ok {
		writeJSON(w, r, http.StatusConflict, updateErrorBody{Error: "no_build", Message: fmt.Sprintf("no build for this platform (%s)", updater.AssetName()), Page: c.Page})
		return
	}
	if err := update.CheckWritable(target); err != nil {
		writeJSON(w, r, http.StatusConflict, updateErrorBody{Error: "install_path_not_writable", Message: err.Error(), Page: c.Page})
		return
	}
	lock, err := update.AcquireLock(s.updates.configDir, target, s.instance)
	var locked *update.LockedError
	if errors.As(err, &locked) {
		writeJSON(w, r, http.StatusConflict, updateErrorBody{Error: "update_in_progress", Message: locked.Error(), Instance: locked.Holder})
		return
	}
	if err != nil {
		writeUpdateError(w, r, http.StatusInternalServerError, "install_failed", err.Error())
		return
	}

	ctx, cancel := context.WithCancel(in.ctx)
	running := &runningInstall{cancel: cancel, done: make(chan struct{})}
	in.running = running
	in.state = installState{State: installRunning, Version: c.Build.Version, Step: update.StepDownload}
	state := in.state.snapshot()
	in.wg.Add(1)
	go s.runInstall(ctx, running, lock, updater, c, target)
	writeJSON(w, r, http.StatusAccepted, installResponse{Install: state, InstallPath: target})
}

type updateProgressEvent struct {
	Instance string      `json:"instance"`
	Version  string      `json:"version"`
	Step     update.Step `json:"step"`
	Received int64       `json:"received"`
	Total    int64       `json:"total"`
}

type updateInstalledEvent struct {
	Instance    string `json:"instance"`
	Version     string `json:"version"`
	InstallPath string `json:"install_path"`
}

type updateFailedEvent struct {
	Instance string `json:"instance"`
	Version  string `json:"version"`
	installError
}

func (s *Server) runInstall(ctx context.Context, running *runningInstall, lock *update.Lock, updater *update.Updater, c update.Candidate, target string) {
	in := s.installer
	defer in.wg.Done()
	defer running.cancel()
	version := c.Build.Version
	err := updater.Install(ctx, c, target, func(p update.Progress) {
		in.mu.Lock()
		defer in.mu.Unlock()
		in.state.Step = p.Step
		in.state.progress = p
		s.events.publish("update.progress", updateProgressEvent{Instance: s.instance, Version: version, Step: p.Step, Received: p.Received, Total: p.Total})
	})
	_ = lock.Release()

	in.mu.Lock()
	defer in.mu.Unlock()
	in.running = nil
	defer close(running.done)
	if err == nil {
		in.state.State = installInstalled
		s.events.publish("update.installed", updateInstalledEvent{Instance: s.instance, Version: version, InstallPath: target})
		return
	}
	failure := &update.Error{Kind: update.KindInstall, Step: in.state.Step, Err: err}
	errors.As(err, &failure)
	in.state.State = installFailed
	in.state.Step = failure.Step
	in.state.Error = &installError{Kind: failure.Kind, Step: failure.Step, Message: failure.Error(), Page: failure.Page}
	s.events.publish("update.failed", updateFailedEvent{Instance: s.instance, Version: version, installError: *in.state.Error})
}

// cancelResponse is the DELETE /update/install response.
type cancelResponse struct {
	Install installState `json:"install"`
}

func (s *Server) serveUpdateCancel(w http.ResponseWriter, r *http.Request) {
	if !s.updatesReady(w, r) {
		return
	}
	in := s.installer
	in.mu.Lock()
	running := in.running
	swapping := in.state.Step == update.StepInstall
	in.mu.Unlock()
	if running == nil {
		writeUpdateError(w, r, http.StatusConflict, "no_install", "no install is running on this instance")
		return
	}
	if swapping {
		writeUpdateError(w, r, http.StatusConflict, "install_not_cancellable", "the install is replacing the installed build and can no longer be cancelled")
		return
	}
	running.cancel()
	select {
	case <-running.done:
	case <-r.Context().Done():
		return
	}
	state := in.current()
	if state.State == installInstalled {
		writeUpdateError(w, r, http.StatusConflict, "install_not_cancellable", "the install replaced the installed build before it could be cancelled")
		return
	}
	writeJSON(w, r, http.StatusOK, cancelResponse{Install: state})
}

type updateAvailableEvent struct {
	Instance string `json:"instance"`
	updateBuildBody
}

// announceAvailable publishes update.available when the available update
// differs from the one last announced. Checks served from the cache report
// the same update again; they publish nothing.
func (s *Server) announceAvailable(status UpdateStatus) {
	key := ""
	if c := status.Available; c != nil {
		key = strings.Join([]string{c.Build.Version, c.Build.Commit, c.Build.Published.UTC().String()}, "|")
	}
	s.announcedMu.Lock()
	defer s.announcedMu.Unlock()
	if key == s.announced {
		return
	}
	s.announced = key
	if key != "" {
		s.events.publish("update.available", updateAvailableEvent{Instance: s.instance, updateBuildBody: *updateBuildFromCandidate(status.Available)})
	}
}

var errInvalidUpdateRequest = errors.New("invalid update request")

// decodeUpdateChannel reads {"channel": string}.
func decodeUpdateChannel(r *http.Request) (string, error) {
	fields, err := decodeBodyFields(r)
	if err != nil || len(fields) != 1 {
		return "", errInvalidUpdateRequest
	}
	// A null or missing channel leaves channel nil.
	var channel *string
	if raw, ok := fields["channel"]; !ok || json.Unmarshal(raw, &channel) != nil || channel == nil {
		return "", errInvalidUpdateRequest
	}
	return *channel, nil
}

// decodeUpdateAutoCheck reads {"auto_check": bool}.
func decodeUpdateAutoCheck(r *http.Request) (bool, error) {
	fields, err := decodeBodyFields(r)
	if err != nil || len(fields) != 1 {
		return false, errInvalidUpdateRequest
	}
	var enabled *bool
	if raw, ok := fields["auto_check"]; !ok || json.Unmarshal(raw, &enabled) != nil || enabled == nil {
		return false, errInvalidUpdateRequest
	}
	return *enabled, nil
}

// decodeReinstall reads {"confirm": bool}. An empty body or {} is no
// confirmation.
func decodeReinstall(r *http.Request) (bool, error) {
	fields, err := decodeBodyFields(r)
	if err != nil {
		return false, err
	}
	if len(fields) == 0 {
		return false, nil
	}
	raw, ok := fields["confirm"]
	if !ok || len(fields) != 1 {
		return false, errInvalidUpdateRequest
	}
	var confirm bool
	if err := json.Unmarshal(raw, &confirm); err != nil {
		return false, errInvalidUpdateRequest
	}
	return confirm, nil
}

// decodeBodyFields reads the small JSON object body of an update or restart
// route, rejecting trailing data; an empty body has no fields.
func decodeBodyFields(r *http.Request) (map[string]json.RawMessage, error) {
	if r.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		return nil, errInvalidUpdateRequest
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil || fields == nil {
		return nil, errInvalidUpdateRequest
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errInvalidUpdateRequest
	}
	return fields, nil
}
