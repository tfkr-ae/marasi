package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/internal/filelock"
	"github.com/tfkr-ae/marasi/internal/update"
	"github.com/tfkr-ae/marasi/service"
	"github.com/tfkr-ae/marasi/wordlist"
)

var projectName string
var requestedProjectPath string
var projectPath string
var proxyAddress string
var proxyPort decimalPort
var controlAddress string
var allowedOrigins []string
var startNoPassword bool

// decimalPort is a pflag.Value for a TCP port parsed in base 10.
type decimalPort uint16

// startupListener signals when Accept is first called so callers can wait until Serve has started.
type startupListener struct {
	net.Listener
	started chan struct{} // closed on the first Accept
	once    sync.Once     // closes started once
}

// Accept records that Serve has started, then accepts the next connection.
func (listener *startupListener) Accept() (net.Conn, error) {
	listener.once.Do(func() { close(listener.started) })
	return listener.Listener.Accept()
}

// Set parses value as a base-10 TCP port.
func (port *decimalPort) Set(value string) error {
	parsed, err := strconv.ParseUint(value, 10, 16)
	if err != nil {
		return err
	}
	*port = decimalPort(parsed)
	return nil
}

// String returns the port in base 10.
func (port *decimalPort) String() string {
	return strconv.FormatUint(uint64(*port), 10)
}

// Type returns the flag type name "port".
func (*decimalPort) Type() string {
	return "port"
}

var errInstanceLockHeld = errors.New("instance lock held")

const (
	shutdownTimeout   = 5 * time.Second
	instancePollDelay = 10 * time.Millisecond
	maxErrorBodySize  = 4 * 1024
)

func init() {
	startCmd.Flags().StringVar(&requestedProjectPath, "project", "", "Project file path, such as /path/project.marasi. Do not set this with --project-name")
	startCmd.Flags().StringVar(&projectName, "project-name", "", "Project name under the default projects directory. Defaults to scratchpad when omitted")
	startCmd.MarkFlagsMutuallyExclusive("project", "project-name")
	startCmd.Flags().StringVar(&proxyAddress, "address", "127.0.0.1", "Proxy listener host or IP, without a port")
	proxyPort = 8080
	startCmd.Flags().Var(&proxyPort, "port", "Proxy listener TCP port")
	startCmd.Flags().StringVar(&controlAddress, "control-address", "", "Also serve the control API at this network address, HOST:PORT, guarded by --password when it is set. Port 0 picks a free port")
	bindEnv(startCmd.Flags(), "project", "MARASI_PROJECT")
	bindEnv(startCmd.Flags(), "project-name", "MARASI_PROJECT_NAME")
	bindEnv(startCmd.Flags(), "address", "MARASI_ADDRESS")
	bindEnv(startCmd.Flags(), "port", "MARASI_PORT")
	startCmd.Flags().BoolVar(&startNoPassword, "no-password", false, "Run the control listener network address with no control password; needed to bind it beyond loopback without --password")
	addAllowOriginFlag(startCmd, &allowedOrigins)
	bindEnv(startCmd.Flags(), "control-address", "MARASI_CONTROL_ADDRESS")
	serviceCmd.AddCommand(startCmd, stopCmd, statusCmd, listServiceInstancesCmd)
	rootCmd.AddCommand(serviceCmd)
}

var serviceCmd = &cobra.Command{
	Use:   "service",
	Short: "Start, stop, and list service instances",
}

var startCmd = &cobra.Command{
	Use:     "start",
	Short:   "Start a service instance",
	PreRunE: prepareProjectPath,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()

		if startNoPassword && cmd.Flags().Changed("password") {
			return fmt.Errorf("%s and --no-password cannot be used together", flagSource("password"))
		}
		if cmd.Flags().Changed("password") {
			if err := checkPasswordToSet(controlPassword, flagSource("password")); err != nil {
				return err
			}
		}
		if controlAddress != "" {
			if _, err := parseControlAddress(controlAddress); err != nil {
				return err
			}
			if err := service.RequirePasswordBeyondLoopback(controlAddress, controlPassword != "", startNoPassword); err != nil {
				return err
			}
		}
		origins, err := checkAllowOrigins(cmd)
		if err != nil {
			return err
		}
		options := serviceOptions{
			configDir:      configDir,
			projectPath:    projectPath,
			instancePath:   instancePath,
			proxyAddress:   proxyAddress,
			proxyPort:      uint16(proxyPort),
			proxyListener:  !noProxyListener,
			controlAddress: controlAddress,
			password:       controlPassword,
			noPassword:     startNoPassword,
			allowedOrigins: allowedOriginsOrNone(origins),
		}
		if serviceChild {
			options.proxyListenerFD = proxyListenerFD
			options.controlListenerFD = controlListenerFD
			return runServiceChild(ctx, options)
		}
		return startServiceProcess(ctx, options, cmd.OutOrStdout(), cmd.ErrOrStderr(), jsonOutput)
	},
}

// allowedOriginsOrNone returns the origins checkAllowOrigins returned, with
// none for nil.
func allowedOriginsOrNone(origins *[]string) []string {
	if origins == nil {
		return nil
	}
	return *origins
}

var stopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop a service instance",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()

		var instanceName string
		if endpoint.remote() {
			name, err := stopRemoteService(ctx, endpoint)
			if err != nil {
				return err
			}
			instanceName = name
		} else {
			if err := stopService(ctx, endpoint.path); err != nil {
				return err
			}
			instanceName = endpoint.name()
		}
		if jsonOutput {
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Instance string `json:"instance"`
				Status   string `json:"status"`
			}{Instance: instanceName, Status: "stopped"}); err != nil {
				return fmt.Errorf("writing service stop result: %w", err)
			}
			return nil
		}
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "instance %s stopped successfully\n", instanceName); err != nil {
			return fmt.Errorf("writing service stop result: %w", err)
		}
		return nil
	},
}

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Print a service instance's status",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()

		return getServiceStatus(ctx, endpoint, jsonOutput, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var listServiceInstancesCmd = &cobra.Command{
	Use:   "list",
	Short: "List service instances",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return listServiceInstances(cmd.Context(), configDir, jsonOutput, cmd.OutOrStdout())
	},
}

func listServiceInstances(ctx context.Context, configDir string, asJSON bool, stdout io.Writer) error {
	instancesDir := filepath.Join(configDir, "instances")
	entries, err := os.ReadDir(instancesDir)
	if errors.Is(err, os.ErrNotExist) {
		entries = nil
	} else if err != nil {
		return fmt.Errorf("reading service instances directory %q: %w", instancesDir, err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".sock") {
			names = append(names, strings.TrimSuffix(entry.Name(), ".sock"))
		}
	}
	sort.Strings(names)

	items := make([]json.RawMessage, 0, len(names))
	var human strings.Builder
	for _, name := range names {
		client := localInstanceEndpoint(name, filepath.Join(instancesDir, name)).client()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://marasi/service/status", nil)
		if err != nil {
			client.Close()
			return fmt.Errorf("creating service status request: %w", err)
		}
		response, requestErr := client.Do(request)
		if requestErr != nil {
			client.Close()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var dialError *net.OpError
			if errors.As(requestErr, &dialError) && dialError.Op == "dial" {
				continue
			}
		}

		var body []byte
		var statusOutput strings.Builder
		running := false
		if requestErr == nil {
			var readErr error
			body, readErr = io.ReadAll(response.Body)
			closeErr := response.Body.Close()
			client.Close()
			if response.StatusCode == http.StatusOK && readErr == nil && closeErr == nil {
				running = writeServiceStatusHuman(body, &statusOutput) == nil
			}
		}

		var item json.RawMessage
		if running {
			item = json.RawMessage(body)
		} else {
			var err error
			item, err = json.Marshal(struct {
				Status   string `json:"status"`
				Instance string `json:"instance"`
			}{Status: "unhealthy", Instance: name})
			if err != nil {
				return fmt.Errorf("encoding unhealthy service instance: %w", err)
			}
		}
		items = append(items, item)
		if !asJSON {
			if human.Len() != 0 {
				human.WriteByte('\n')
			}
			if running {
				human.WriteString(statusOutput.String())
			} else {
				fmt.Fprintf(&human, "status: unhealthy\ninstance: %s\n", name)
			}
		}
	}

	if asJSON {
		if err := json.NewEncoder(stdout).Encode(struct {
			Items []json.RawMessage `json:"items"`
		}{Items: items}); err != nil {
			return fmt.Errorf("writing service instances: %w", err)
		}
		return nil
	}
	if _, err := io.WriteString(stdout, human.String()); err != nil {
		return fmt.Errorf("writing service instances: %w", err)
	}
	return nil
}

// getServiceStatus queries and prints the selected service instance's status.
func getServiceStatus(ctx context.Context, target instanceEndpoint, asJSON bool, stdout, stderr io.Writer) error {
	client := target.client()
	defer client.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://marasi/service/status", nil)
	if err != nil {
		return fmt.Errorf("creating service status request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return target.unreachable(err)
	}

	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil {
		return errors.Join(
			wrapError("reading service status response", readErr),
			wrapError("closing service status response", closeErr),
		)
	}
	if response.StatusCode != http.StatusOK {
		if asJSON {
			return controlAPIError("getting service status", response.Status, body)
		}
		return fmt.Errorf("getting service status: %s", response.Status)
	}
	if target.remote() {
		return writeRemoteServiceStatus(body, service.APILevel, asJSON, stdout, stderr)
	}
	if asJSON {
		if _, err := stdout.Write(body); err != nil {
			return fmt.Errorf("writing service status response: %w", err)
		}
		return nil
	}
	return writeServiceStatusHuman(body, stdout)
}

// writeRemoteServiceStatus writes a remote instance's status with this CLI's
// version and API level beside the instance's, since the two machines update
// separately. It warns when the API levels differ, cliAPI being this CLI's;
// differing versions alone do not warn. Under --json the CLI's fields and the
// warning go in the status object, which keeps stderr empty.
func writeRemoteServiceStatus(body []byte, cliAPI int, asJSON bool, stdout, stderr io.Writer) error {
	var status map[string]json.RawMessage
	if err := json.Unmarshal(body, &status); err != nil || status == nil {
		return errors.New("invalid service status: must be a JSON object")
	}
	var instanceVersion string
	if err := json.Unmarshal(status["version"], &instanceVersion); err != nil || instanceVersion == "" {
		return errors.New("invalid service status: version must be a non-empty string")
	}
	instanceAPI, err := statusAPILevel(status["api"])
	if err != nil {
		return err
	}
	warning := ""
	switch {
	case instanceAPI == 0:
		warning = fmt.Sprintf("this marasi speaks API level %d but the instance reports no API level", cliAPI)
	case instanceAPI != cliAPI:
		warning = fmt.Sprintf("this marasi speaks API level %d but the instance speaks API level %d", cliAPI, instanceAPI)
	}

	if asJSON {
		// Append the fields rather than re-encoding the map, so the
		// instance's own fields keep their order.
		var extra strings.Builder
		cliVersion, _ := json.Marshal(version)
		fmt.Fprintf(&extra, `,"cli_version":%s,"cli_api":%d`, cliVersion, cliAPI)
		if warning != "" {
			warningJSON, _ := json.Marshal(warning)
			fmt.Fprintf(&extra, `,"warning":%s`, warningJSON)
		}
		object := bytes.TrimSuffix(bytes.TrimSpace(body), []byte("}"))
		if _, err := fmt.Fprintf(stdout, "%s%s}\n", object, extra.String()); err != nil {
			return fmt.Errorf("writing service status response: %w", err)
		}
		return nil
	}
	if err := writeServiceStatusHuman(body, stdout); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "cli version: %s\ncli api: %d\n", version, cliAPI); err != nil {
		return fmt.Errorf("writing service status: %w", err)
	}
	if warning != "" {
		if _, err := fmt.Fprintf(stderr, "warning: %s\n", warning); err != nil {
			return fmt.Errorf("writing service status: %w", err)
		}
	}
	return nil
}

// statusAPILevel decodes a service status "api" field. It returns 0 when the
// field is absent, as from an instance older than API levels.
func statusAPILevel(raw json.RawMessage) (int, error) {
	if raw == nil {
		return 0, nil
	}
	var level int
	if err := json.Unmarshal(raw, &level); err != nil || level < 1 {
		return 0, errors.New("invalid service status: api must be a positive integer")
	}
	return level, nil
}

// writeServiceStatusHuman validates and writes the service status projection.
func writeServiceStatusHuman(body []byte, stdout io.Writer) error {
	var status struct {
		Status  *string `json:"status"`
		Version *string `json:"version"`
		// API is absent from instances older than API levels.
		API           json.RawMessage `json:"api"`
		Channel       json.RawMessage `json:"channel"`
		Instance      *string         `json:"instance"`
		Project       *string         `json:"project"`
		ProxyListener json.RawMessage `json:"proxy_listener"`
		// RestartRequired is absent from instances older than updates.
		RestartRequired *bool `json:"restart_required"`
		// UpstreamProxy and UpstreamProxyConfigured are absent from
		// instances older than upstream proxies.
		UpstreamProxy           *string `json:"upstream_proxy"`
		UpstreamProxyConfigured *bool   `json:"upstream_proxy_configured"`
		// ControlListener is absent from instances older than the control
		// listener's network address.
		ControlListener json.RawMessage `json:"control_listener"`
		// OS is absent from instances older than remote control.
		OS *string `json:"os"`
		// RunID is absent from instances older than the run id.
		RunID *string `json:"run_id"`
	}
	if err := json.Unmarshal(body, &status); err != nil {
		return fmt.Errorf("decoding service status: %w", err)
	}
	if status.Status == nil || *status.Status != "running" {
		return errors.New("invalid service status: status must be running")
	}
	if status.Version == nil || *status.Version == "" {
		return errors.New("invalid service status: version must be a non-empty string")
	}
	api, err := statusAPILevel(status.API)
	if err != nil {
		return err
	}
	if status.Instance == nil || *status.Instance == "" {
		return errors.New("invalid service status: instance must be a non-empty string")
	}
	if strings.TrimSpace(*status.Instance) != *status.Instance {
		return errors.New("invalid service status: instance must be canonical")
	}
	if status.Project == nil || *status.Project == "" {
		return errors.New("invalid service status: project must be a non-empty string")
	}
	canonicalProject, err := resolveProjectPath(*status.Project)
	if err != nil || canonicalProject != *status.Project {
		return errors.New("invalid service status: project must be canonical")
	}
	if status.ProxyListener == nil {
		return errors.New("invalid service status: proxy_listener is missing")
	}
	proxyListener := "inactive"
	if string(status.ProxyListener) != "null" {
		var address string
		if err := json.Unmarshal(status.ProxyListener, &address); err != nil || address == "" {
			return errors.New("invalid service status: proxy_listener must be a non-empty string or null")
		}
		proxyListener = address
	}

	// A development build has no channel (null). An instance from a build
	// older than the channel field reports none; it is still shown.
	channel := "none"
	if status.Channel == nil {
		channel = "unknown"
	} else if string(status.Channel) != "null" {
		if err := json.Unmarshal(status.Channel, &channel); err != nil || channel == "" {
			return errors.New("invalid service status: channel must be a non-empty string or null")
		}
	}

	var output strings.Builder
	fmt.Fprintf(&output, "status: %s\nversion: %s\n", *status.Status, *status.Version)
	if api != 0 {
		fmt.Fprintf(&output, "api: %d\n", api)
	}
	fmt.Fprintf(&output, "channel: %s\ninstance: %s\nproject: %s\nproxy listener: %s\n", channel, *status.Instance, *status.Project, proxyListener)
	if status.RestartRequired != nil {
		fmt.Fprintf(&output, "restart required: %s\n", yesNo(*status.RestartRequired))
	}
	if status.UpstreamProxy != nil {
		switch {
		case *status.UpstreamProxy == "":
			output.WriteString("upstream proxy: none\n")
		case status.UpstreamProxyConfigured != nil && !*status.UpstreamProxyConfigured:
			fmt.Fprintf(&output, "upstream proxy: %s (not configured on this machine; requests fail)\n", *status.UpstreamProxy)
		default:
			fmt.Fprintf(&output, "upstream proxy: %s\n", *status.UpstreamProxy)
		}
	}
	if status.ControlListener != nil {
		controlListener := "none"
		if string(status.ControlListener) != "null" {
			if err := json.Unmarshal(status.ControlListener, &controlListener); err != nil || controlListener == "" {
				return errors.New("invalid service status: control_listener must be a non-empty string or null")
			}
		}
		fmt.Fprintf(&output, "control listener network address: %s\n", controlListener)
	}
	if status.OS != nil {
		fmt.Fprintf(&output, "os: %s\n", *status.OS)
	}
	if status.RunID != nil {
		fmt.Fprintf(&output, "run id: %s\n", *status.RunID)
	}
	if _, err := io.WriteString(stdout, output.String()); err != nil {
		return fmt.Errorf("writing service status: %w", err)
	}
	return nil
}

// startService starts a proxy instance and writes the listener address to stderr when ready.
func startService(ctx context.Context, configDir, projectPath, instancePath, address string, port uint16, stderr io.Writer) (resultErr error) {
	return startServiceReady(ctx, configDir, projectPath, instancePath, address, port, func(proxyListener string) error {
		_, err := fmt.Fprintf(stderr, "proxy listener started on %s\n", proxyListener)
		return err
	})
}

// startServiceReady starts a proxy instance and calls ready with the proxy listener address.
func startServiceReady(ctx context.Context, configDir, projectPath, instancePath, address string, port uint16, ready func(string) error) (resultErr error) {
	options := serviceOptions{configDir: configDir, projectPath: projectPath, instancePath: instancePath, proxyAddress: address, proxyPort: port, proxyListener: true}
	return startServiceInstance(ctx, options, func(started serviceStarted) error {
		return ready(started.proxyListener)
	})
}

// serviceStarted is what a started instance is listening on.
type serviceStarted struct {
	proxyListener   string // proxy listener address, "" when none
	controlListener string // control listener network address, "" when none
}

// serviceOptions is what a service instance starts with.
type serviceOptions struct {
	configDir      string
	projectPath    string
	instancePath   string
	proxyAddress   string   // proxy listener host
	proxyPort      uint16   // proxy listener port; 0 picks a free one
	proxyListener  bool     // start the proxy listener
	controlAddress string   // control listener network address as HOST:PORT, "" for none
	password       string   // control password guarding the network address, "" for none
	noPassword     bool     // --no-password: consent to no password beyond loopback
	allowedOrigins []string // origins allowed without a password, as service.CheckAllowedOrigins returns them
	// proxyListenerFD and controlListenerFD are inherited sockets a restarted
	// child serves instead of binding proxyAddress and controlAddress, 0 for
	// none (docs/adr/2026-10-18-restart-hands-over-and-rolls-back.md).
	proxyListenerFD   int
	controlListenerFD int
}

// startServiceInstance starts a proxy instance and calls ready with what it
// listens on. The proxy listener is started only when options.proxyListener
// is true, and the control listener's network address only when
// options.controlAddress is not empty.
func startServiceInstance(ctx context.Context, options serviceOptions, ready func(serviceStarted) error) (resultErr error) {
	local := localInstanceEndpoint(filepath.Base(options.instancePath), options.instancePath)
	socketPath := local.socketPath()
	lockPath := local.lockPath()
	logFile, err := openInstanceLog(options.instancePath + ".log")
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, wrapError("closing instance log", logFile.Close()))
	}()
	logger := slog.New(slog.NewTextHandler(logFile, nil))

	proxy, err := marasi.New(marasi.WithLogger(logger), marasi.WithConfigDir(options.configDir))
	if err != nil {
		return fmt.Errorf("starting proxy with config dir: %w", err)
	}
	if err := service.WriteDefaultTestCaseChecklist(options.configDir); err != nil {
		return err
	}

	wordlists, err := wordlist.NewManager(options.configDir)
	if err != nil {
		return fmt.Errorf("creating wordlist manager: %w", err)
	}

	// The network address closes last, after the project and the instance
	// claim are released, because a remote service stop waits for it to stop
	// answering and must return only once the instance is gone.
	var controlNetwork *service.ControlAddress
	defer func() {
		if controlNetwork == nil {
			return
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		resultErr = errors.Join(resultErr, controlNetwork.Shutdown(shutdownCtx))
	}()
	closeProxy := func() error { return nil }
	closeProject := func() error { return nil }
	releaseClaim := func() error { return nil }
	defer func() {
		resultErr = errors.Join(resultErr, cleanupService(closeProxy, closeProject, releaseClaim))
	}()

	listenerLifecycle := service.NewListenerLifecycle(proxy, logFile)
	projects := service.NewProjectLifecycle(proxy, options.configDir, wordlists, logger, listenerLifecycle.ExtensionEvents)
	var shutdownOnce sync.Once
	var shutdownErr error
	closeProxy = func() error {
		shutdownOnce.Do(func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			defer cancel()
			shutdownErr = listenerLifecycle.ShutdownContext(shutdownCtx)
		})
		return shutdownErr
	}
	listenerLifecycle.BindProject(projects)
	if filepath.Clean(filepath.Dir(options.projectPath)) == service.ProjectsDir(filepath.Clean(options.configDir)) {
		if err := service.CreateProjectsDir(options.configDir); err != nil {
			return err
		}
	}
	if err := projects.Open(ctx, options.projectPath); err != nil {
		return fmt.Errorf("opening project: %w", err)
	}
	closeProject = projects.Shutdown

	err = proxy.WithOptions(
		marasi.WithWordlistManager(wordlists),
		marasi.WithBasePipeline(),
		marasi.WithDefaultModifierPipeline(),
		marasi.WithTLSContext(ctx),
	)
	if err != nil {
		return fmt.Errorf("starting proxy base options: %w", err)
	}
	claim, err := claimInstanceName(socketPath, lockPath)
	if err != nil {
		return err
	}
	releaseClaim = claim.release

	serviceCtx, stopService := context.WithCancel(ctx)
	defer stopService()
	instanceName := filepath.Base(options.instancePath)
	serviceServer := service.NewServer(proxy, listenerLifecycle, projects, stopService, version, instanceName, projects.Path())
	updates, err := service.NewUpdates(service.UpdatesConfig{
		ConfigDir:    proxy.ConfigDir,
		Version:      version,
		BuildChannel: buildChannel,
		PublicKey:    signingPublicKey,
	})
	if err != nil {
		// A build that cannot name itself still serves; it just never checks.
		logger.Warn("Updates are off: the build identity is invalid", "error", err)
	}
	if updates == nil {
		updates, err = service.NewUpdates(service.UpdatesConfig{ConfigDir: proxy.ConfigDir, Version: version})
		if err != nil {
			return fmt.Errorf("starting updates: %w", err)
		}
	}
	serviceServer.SetUpdates(updates)
	if target, err := update.Executable(); err == nil {
		// A Windows install leaves the replaced build beside the new one.
		_ = update.CleanupAside(target)
	}
	if handlerErr := proxy.WithOptions(
		marasi.WithRequestHandler(serviceServer.HandleRequest),
		marasi.WithResponseHandler(serviceServer.HandleResponse),
		marasi.WithInterceptHandler(serviceServer.HandleIntercept),
		marasi.WithCheckpointAbandonedHandler(serviceServer.HandleCheckpointAbandoned),
		marasi.WithWebSocketOpenHandler(serviceServer.HandleWebSocketOpen),
		marasi.WithWebSocketMessageHandler(serviceServer.HandleWebSocketMessage),
		marasi.WithWebSocketProgressHandler(serviceServer.HandleWebSocketProgress),
		marasi.WithWebSocketCloseHandler(serviceServer.HandleWebSocketClose),
		marasi.WithWebSocketInterceptHandler(serviceServer.HandleWebSocketIntercept),
		marasi.WithWebSocketHandshakeEndedHandler(serviceServer.HandleWebSocketHandshakeEnded),
		marasi.WithStreamedPairStartedHandler(serviceServer.HandleStreamedPairStarted),
		marasi.WithStreamedPairUpdatedHandler(serviceServer.HandleStreamedPairUpdated),
		marasi.WithStreamMessageHandler(serviceServer.HandleStreamMessage),
		marasi.WithStreamMessageProgressHandler(serviceServer.HandleStreamMessageProgress),
		marasi.WithStreamedPairEndedHandler(serviceServer.HandleStreamedPairEnded),
		marasi.WithLaunchStartedHandler(serviceServer.HandleLaunchStarted),
		marasi.WithLaunchFinishedHandler(serviceServer.HandleLaunchFinished),
		marasi.WithLaunchConnectionOpenedHandler(serviceServer.HandleLaunchConnectionOpened),
		marasi.WithLaunchConnectionClosedHandler(serviceServer.HandleLaunchConnectionClosed),
	); handlerErr != nil {
		return fmt.Errorf("installing traffic event handlers: %w", handlerErr)
	}

	serviceServer.EnableRestart(successorStarter{claim: claim, configDir: options.configDir, instancePath: options.instancePath, readyTimeout: restartReadyTimeout}.start)

	controlNetwork = serviceServer.EnableControlAddress(options.password, options.allowedOrigins, logFile)

	var started serviceStarted
	if options.proxyListener && options.proxyListenerFD != 0 {
		socket, err := inheritedListener(options.proxyListenerFD, "proxy listener")
		if err != nil {
			return err
		}
		listenerStatus, err := listenerLifecycle.StartOn(serviceCtx, socket)
		if err != nil {
			return fmt.Errorf("serving inherited proxy listener: %w", err)
		}
		started.proxyListener = *listenerStatus.ProxyListener
	} else if options.proxyListener {
		listenerStatus, err := listenerLifecycle.Start(serviceCtx, service.ListenerSettings{Address: &options.proxyAddress, Port: &options.proxyPort})
		if err != nil {
			return fmt.Errorf("binding proxy listener on address %s port %d: %w", options.proxyAddress, options.proxyPort, err)
		}
		started.proxyListener = *listenerStatus.ProxyListener
	}
	if options.controlAddress != "" {
		settings, err := parseControlAddress(options.controlAddress)
		if err != nil {
			return err
		}
		var access service.ControlAccess
		if options.noPassword {
			access.Password = service.RemovePassword()
		}
		var controlStatus service.ControlListenerStatus
		if options.controlListenerFD != 0 {
			socket, err := inheritedListener(options.controlListenerFD, "control listener network address")
			if err != nil {
				return err
			}
			controlStatus, err = controlNetwork.StartOn(serviceCtx, socket, access)
			if err != nil {
				return fmt.Errorf("serving inherited control listener network address: %w", err)
			}
		} else {
			controlStatus, err = controlNetwork.Start(serviceCtx, settings, access)
			if err != nil {
				return fmt.Errorf("binding control listener network address on %s: %w", options.controlAddress, err)
			}
		}
		started.controlListener = *controlStatus.ControlListener
	}

	server := &http.Server{Handler: serviceServer}
	// Drain proxy traffic alongside control requests, using the same grace period.
	// Deferred cleanup joins this callback before closing the project database.
	server.RegisterOnShutdown(func() { _ = closeProxy() })
	updatesDone := make(chan struct{})
	go func() {
		defer close(updatesDone)
		updates.Run(serviceCtx)
	}()
	defer func() {
		stopService()
		<-updatesDone
	}()
	return serveControlAPIReady(serviceCtx, server, claim.listener, shutdownTimeout, func() error {
		return ready(started)
	})
}

// inheritedListener serves the listening socket a restarting instance passed
// on descriptor fd. The descriptor closes; the listener holds its own copy.
func inheritedListener(fd int, name string) (net.Listener, error) {
	file := os.NewFile(uintptr(fd), name)
	if file == nil {
		return nil, fmt.Errorf("opening inherited %s on descriptor %d: invalid descriptor", name, fd)
	}
	defer file.Close()
	listener, err := net.FileListener(file)
	if err != nil {
		return nil, fmt.Errorf("opening inherited %s on descriptor %d: %w", name, fd, err)
	}
	return listener, nil
}

// stopService stops the instance at instancePath. A missing socket and lock is success.
func stopService(ctx context.Context, instancePath string) error {
	target := localInstanceEndpoint(filepath.Base(instancePath), instancePath)
	socketPath := target.socketPath()
	lockPath := target.lockPath()
	if _, err := os.Stat(socketPath); errors.Is(err, os.ErrNotExist) {
		if _, lockErr := os.Stat(lockPath); errors.Is(lockErr, os.ErrNotExist) {
			return nil
		} else if lockErr != nil {
			return fmt.Errorf("checking instance lock %s: %w", lockPath, lockErr)
		}
		return waitForInstanceStop(ctx, lockPath)
	} else if err != nil {
		return fmt.Errorf("checking instance socket %s: %w", socketPath, err)
	}

	client := target.client()
	defer client.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://marasi/service/stop", nil)
	if err != nil {
		return fmt.Errorf("creating service stop request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("dialing instance socket %s: %w", socketPath, err)
		}
		return waitForInstanceStop(ctx, lockPath)
	}

	if response.StatusCode != http.StatusAccepted {
		body, readErr := io.ReadAll(io.LimitReader(response.Body, maxErrorBodySize))
		closeErr := response.Body.Close()
		responseErr := fmt.Errorf("stopping service: %s: %s", response.Status, body)
		return errors.Join(
			responseErr,
			wrapError("reading service stop response", readErr),
			wrapError("closing service stop response", closeErr),
		)
	}

	closeErr := response.Body.Close()
	waitErr := waitForInstanceStop(ctx, lockPath)
	return errors.Join(
		wrapError("closing service stop response", closeErr),
		waitErr,
	)
}

// stopRemoteService stops the instance at a network address and returns its
// name. The instance's lock file is on its own machine, so the wait is for
// the instance to stop answering at the address instead, bounded by ctx as
// the local wait on the lock is.
func stopRemoteService(ctx context.Context, target instanceEndpoint) (string, error) {
	// The URL does not name the instance, so its status does.
	response, err := dialInstance(ctx, target, http.MethodGet, "/service/status", "", nil)
	if err != nil {
		return "", err
	}
	if err := rejectInstanceStatus("getting service status", response, true); err != nil {
		return "", err
	}
	var status struct {
		Instance string `json:"instance"`
	}
	if err := json.Unmarshal(response.Body, &status); err != nil || status.Instance == "" {
		return "", errors.New("invalid service status: instance must be a non-empty string")
	}

	response, err = dialInstance(ctx, target, http.MethodPost, "/service/stop", "", nil)
	var notRunning instanceNotRunningError
	switch {
	case errors.As(err, &notRunning):
		// The instance closed the connection before answering, which a
		// stopping instance may do; the wait below confirms it is gone.
	case err != nil:
		return "", err
	case response.StatusCode != http.StatusAccepted:
		return "", controlAPIError("stopping service", response.Status, response.Body)
	}

	ticker := time.NewTicker(instancePollDelay)
	defer ticker.Stop()
	for {
		gone, err := remoteInstanceGone(ctx, target, status.Instance)
		if err != nil {
			return "", err
		}
		if gone {
			return status.Instance, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

// remoteInstanceGone reports whether the instance named instance no longer
// answers at target. A refused connection says so, and so does any answer
// that is not that instance's status: a TLS reverse proxy keeps accepting
// once the instance behind it exits, and answers 502 instead.
func remoteInstanceGone(ctx context.Context, target instanceEndpoint, instance string) (bool, error) {
	response, err := dialInstance(ctx, target, http.MethodGet, "/service/status", "", nil)
	var notRunning instanceNotRunningError
	switch {
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.As(err, &notRunning), errors.Is(err, service.ErrPasswordRejected):
		return true, nil
	case err != nil:
		// A response cut off mid-read is a stopping instance; ask again.
		return false, nil
	case response.StatusCode != http.StatusOK:
		return true, nil
	}
	var status struct {
		Instance string `json:"instance"`
	}
	if err := json.Unmarshal(response.Body, &status); err != nil {
		return true, nil
	}
	return status.Instance != instance, nil
}

// waitForInstanceStop polls until lockPath can be locked, or ctx is cancelled.
func waitForInstanceStop(ctx context.Context, lockPath string) error {
	ticker := time.NewTicker(instancePollDelay)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		lock, err := acquireInstanceLock(lockPath)
		if err == nil {
			return errors.Join(
				wrapError("unlocking instance probe", filelock.Unlock(lock)),
				wrapError("closing instance probe", lock.Close()),
			)
		}
		if !errors.Is(err, errInstanceLockHeld) {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// cleanupService closes the proxy, unlocks the project, and releases the instance claim.
func cleanupService(closeProxy, unlockProject, releaseInstance func() error) error {
	proxyErr := wrapError("closing proxy", closeProxy())
	projectErr := unlockProject()
	instanceErr := releaseInstance()
	return errors.Join(
		proxyErr,
		projectErr,
		instanceErr,
	)
}

// serveControlAPI serves server on listener until ctx is cancelled, then shuts down within timeout.
func serveControlAPI(ctx context.Context, server *http.Server, listener net.Listener, timeout time.Duration) error {
	return serveControlAPIReady(ctx, server, listener, timeout, nil)
}

// serveControlAPIReady is serveControlAPI plus a ready hook after the listener starts accepting.
func serveControlAPIReady(ctx context.Context, server *http.Server, listener net.Listener, timeout time.Duration, ready func() error) error {
	readyListener := &startupListener{Listener: listener, started: make(chan struct{})}
	serveResult := make(chan error, 1)
	go func() {
		serveResult <- server.Serve(readyListener)
	}()

	select {
	case <-readyListener.started:
		if ready != nil {
			if err := ready(); err != nil {
				return errors.Join(err, wrapError("closing control server", server.Close()), wrapError("serving control API", <-serveResult))
			}
		}
	case <-ctx.Done():
		return shutdownControlAPI(server, serveResult, timeout)
	case err := <-serveResult:
		return errors.Join(
			wrapError("serving control API", err),
			wrapError("closing control server", server.Close()),
		)
	}

	select {
	case <-ctx.Done():
		return shutdownControlAPI(server, serveResult, timeout)
	case err := <-serveResult:
		return errors.Join(
			wrapError("serving control API", err),
			wrapError("closing control server", server.Close()),
		)
	}
}

// shutdownControlAPI shuts down server within timeout, then waits for Serve to return.
func shutdownControlAPI(server *http.Server, serveResult <-chan error, timeout time.Duration) error {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	shutdownErr := server.Shutdown(shutdownCtx)
	cancel()

	var closeErr error
	if shutdownErr != nil {
		closeErr = server.Close()
	}
	serveErr := <-serveResult
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}

	return errors.Join(
		wrapError("shutting down control server", shutdownErr),
		wrapError("force closing control server", closeErr),
		wrapError("serving control API", serveErr),
	)
}

// wrapError returns nil if err is nil, otherwise annotates err with action.
func wrapError(action string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", action, err)
}

// prepareProjectPath resolves the startup selector into projectPath.
func prepareProjectPath(cmd *cobra.Command, _ []string) error {
	pathSelected := cmd.Flags().Changed("project")
	nameSelected := cmd.Flags().Changed("project-name")
	if pathSelected && nameSelected {
		return errors.New("--project and --project-name are mutually exclusive")
	}

	var path string
	var err error
	if pathSelected {
		path, err = resolveProjectPath(requestedProjectPath)
	} else {
		name := projectName
		if !nameSelected {
			name = "scratchpad"
		}
		path, err = resolveNamedProjectPath(configDir, name)
	}
	if err != nil {
		return err
	}
	projectPath = path
	return nil
}

// resolveProjectPath returns the canonical absolute path for a project file.
func resolveProjectPath(path string) (string, error) { return service.ResolveProjectPath(path) }

// resolveNamedProjectPath returns a named project under configDir/projects.
func resolveNamedProjectPath(configDir, name string) (string, error) {
	return service.ResolveNamedProjectPath(configDir, name)
}

// claimInstance locks lockPath and listens on socketPath.
func claimInstance(socketPath, lockPath string) (net.Listener, *os.File, error) {
	if err := prepareInstancesDir(filepath.Dir(socketPath)); err != nil {
		return nil, nil, err
	}
	lock, err := acquireInstanceLock(lockPath)
	if err != nil {
		return nil, nil, err
	}
	listener, err := listenOnInstanceSocket(socketPath)
	if err != nil {
		filelock.Unlock(lock)
		lock.Close()
		return nil, nil, err
	}

	return listener, lock, nil
}

// prepareInstancesDir creates path with instance-only permissions.
func prepareInstancesDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return fmt.Errorf("creating instances directory: %w", err)
	}
	if err := secureInstancesDir(path); err != nil {
		return fmt.Errorf("securing instances directory: %w", err)
	}
	return nil
}

// openInstanceLog appends to path, creating it with instance-only permissions.
func openInstanceLog(path string) (*os.File, error) {
	if err := prepareInstancesDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	logFile, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("opening instance log %s: %w", path, err)
	}
	if err := secureInstanceFile(path); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("securing instance log %s: %w", path, err)
	}
	return logFile, nil
}

// acquireInstanceLock creates path and takes an exclusive lock.
// errInstanceLockHeld means another process holds it.
func acquireInstanceLock(path string) (*os.File, error) {
	lock, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, fmt.Errorf("opening instance lock %s: %w", path, err)
	}
	if err := secureInstanceFile(path); err != nil {
		lock.Close()
		return nil, fmt.Errorf("securing instance lock %s: %w", path, err)
	}
	if err := filelock.TryLock(lock); err != nil {
		lock.Close()
		if filelock.IsUnavailable(err) {
			return nil, fmt.Errorf("instance already running: %w: %v", errInstanceLockHeld, err)
		}
		return nil, fmt.Errorf("locking instance %s: %w", path, err)
	}
	return lock, nil
}

// listenOnInstanceSocket listens on a Unix socket at path after removing a stale file.
func listenOnInstanceSocket(path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("removing stale instance socket %s: %w", path, err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listening on instance socket %s: %w", path, err)
	}
	if err := secureInstanceFile(path); err != nil {
		listener.Close()
		os.Remove(path)
		return nil, fmt.Errorf("securing instance socket %s: %w", path, err)
	}
	return listener, nil
}

// releaseInstance closes the listener, removes socketPath, and unlocks the instance lock.
func releaseInstance(listener net.Listener, socketPath string, lock *os.File) error {
	closeListenerErr := listener.Close()
	if errors.Is(closeListenerErr, net.ErrClosed) {
		closeListenerErr = nil
	}
	removeSocketErr := os.Remove(socketPath)
	if errors.Is(removeSocketErr, os.ErrNotExist) {
		removeSocketErr = nil
	}

	return errors.Join(
		wrapError("closing instance listener", closeListenerErr),
		wrapError("removing instance socket", removeSocketErr),
		wrapError("unlocking instance", filelock.Unlock(lock)),
		wrapError("closing instance lock", lock.Close()),
	)
}

// lockProject is retained for ownership probes in service integration tests.
func lockProject(path string) (func() error, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := filelock.TryLock(lock); err != nil {
		lock.Close()
		return nil, fmt.Errorf("project already open: %w", err)
	}
	return func() error {
		return errors.Join(
			wrapError("unlocking project", filelock.Unlock(lock)),
			wrapError("closing project lock", lock.Close()),
		)
	}, nil
}

// yesNo writes a boolean the way human output does.
func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}
