package marasi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/viper"
	"github.com/tfkr-ae/marasi/chrome"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
	"github.com/tfkr-ae/marasi/wordlist"
)

// RepositoryProvider defines the interface for a provider of all data repositories
// used by the proxy. This allows for easy injection of a database implementation.
// In the service, the proxy holds it wrapped in a log-publishing repository, so a
// type assertion to *db.Repository or to a wider interface fails silently there,
// even though it passes in tests that use a bare *db.Repository. Add the method
// here instead.
type RepositoryProvider interface {
	domain.TrafficRepository
	domain.ExtensionRepository
	domain.LaunchpadRepository
	domain.ArmoryRepository
	domain.WaypointRepository
	domain.StatsRepository
	domain.ConfigRepository
	domain.LogRepository
	domain.ReportingRepository
	domain.WebSocketRepository
	domain.StreamRepository
	domain.ProtoSchemaRepository
	domain.ScopeRepository
	domain.DocumentRepository
	domain.ProjectRepository
	domain.CheckpointRepository
	domain.WorkshopRepository
	io.Closer
	// RefreshStatisticsIfDue refreshes the planner statistics when captures
	// have marked them due (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md). The database writer calls it when idle.
	RefreshStatisticsIfDue()
}

// WithOptions applies a series of configuration functions to the proxy instance.
// Each option function can modify the proxy configuration and return an error if it fails.
//
// Parameters:
//   - options: Variadic list of configuration functions
//
// Returns:
//   - error: First error encountered from any option function
func (proxy *Proxy) WithOptions(options ...func(*Proxy) error) error {
	for _, option := range options {
		err := option(proxy)
		if err != nil {
			return fmt.Errorf("applying option on marasi: %w", err)
		}
	}
	return nil
}

// WithConfigDir configures the proxy to use the specified configuration directory.
// It creates the directory if it doesn't exist and initializes the configuration file using Viper.
//
// Parameters:
//   - appConfigDir: Path to the configuration directory
//
// Returns:
//   - func(*Proxy) error: Configuration function that sets up the config directory
func WithConfigDir(appConfigDir string) func(*Proxy) error {
	return func(proxy *Proxy) error {
		_, err := os.ReadDir(appConfigDir)
		if err != nil {
			if os.IsNotExist(err) {
				proxy.Logger.Info("Creating config directory")
				err = os.MkdirAll(appConfigDir, 0700)
				if err != nil {
					return fmt.Errorf("creating config dir %s: %w", appConfigDir, err)
				}
			} else {
				return fmt.Errorf("checking if directory exists %s: %w", appConfigDir, err)
			}
		}
		proxy.ConfigDir = appConfigDir
		viperInstance := viper.New()
		viperInstance.SetConfigName("marasi_config")
		viperInstance.SetConfigType("yaml")
		viperInstance.AddConfigPath(appConfigDir)
		viperInstance.SetDefault("chrome_dirs", []chrome.PathConfig{})
		viperInstance.SetDefault("chrome_profiles", []string{})
		// The file can come to hold upstream proxy credentials, so it is
		// created owner-only.
		viperInstance.SetConfigPermissions(configFileMode)
		err = viperInstance.ReadInConfig()
		if err != nil {
			if _, ok := err.(viper.ConfigFileNotFoundError); ok {
				err = viperInstance.SafeWriteConfig()
				if err != nil {
					if readErr := viperInstance.ReadInConfig(); readErr != nil {
						return errors.Join(
							fmt.Errorf("writing config file: %w", err),
							fmt.Errorf("reading concurrently created config file: %w", readErr),
						)
					}
				}
			} else {
				return fmt.Errorf("reading config file: %w", err)
			}
		}
		if err := viperInstance.Unmarshal(&proxy.Config); err != nil {
			return fmt.Errorf("unmarshalling config to struct: %w", err)
		}
		if err := proxy.Config.validate(); err != nil {
			return fmt.Errorf("invalid configuration: %w", err)
		}
		if err := restrictConfigWithCredentials(filepath.Join(appConfigDir, "marasi_config.yaml"), proxy.Config.UpstreamProxies); err != nil {
			return err
		}
		proxy.Config.viper = viperInstance

		proxy.Config.DesktopOS = runtime.GOOS
		proxy.Config.ConfigDir = appConfigDir
		return nil
	}
}

// WithCheckpoint loads a dedicated isolated Checkpoint predicate runtime into the proxy.
func WithCheckpoint(cfg domain.CheckpointConfig) func(*Proxy) error {
	return func(proxy *Proxy) error {
		rt := extensions.NewCheckpointRuntime(cfg)
		if err := rt.Load(context.Background()); err != nil {
			return fmt.Errorf("loading checkpoint script: %w", err)
		}
		proxy.SetCheckpointRuntime(rt)
		return nil
	}
}

// WithCheckpointRuntime attaches a pre-configured isolated Checkpoint predicate runtime to the proxy.
func WithCheckpointRuntime(rt *extensions.CheckpointRuntime) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.SetCheckpointRuntime(rt)
		return nil
	}
}

// preparePackagedExtensionRuntime initializes a packaged extension runtime for
// direct Go library callers using WithExtension / WithExtensions.
func preparePackagedExtensionRuntime(proxy *Proxy, extension *domain.Extension, options []func(*extensions.Runtime) error) (*extensions.Runtime, error) {
	if extension == nil {
		return nil, errors.New("extension is nil")
	}
	ext := &extensions.Runtime{Data: extension}
	ext.SetParentExecutionContext(context.Background())
	if extension.State == domain.ExtensionStateRemoved || !extension.Enabled {
		return ext, nil
	}

	var (
		pkgID           string
		permissions     []domain.ExtensionPermission
		declaredSecrets []string
		index           *domain.ExtensionIndex
	)
	if extension.PackageID != nil {
		pkgID = *extension.PackageID
	}
	if extension.ManifestJSON != nil {
		manifest, err := domain.ParseExtensionManifest([]byte(*extension.ManifestJSON))
		if err != nil {
			return nil, fmt.Errorf("parsing manifest for extension %s: %w", extension.Name, err)
		}
		if pkgID == "" {
			pkgID = manifest.ID
		}
		permissions = manifest.SortedPermissions()
		for _, s := range manifest.Secrets {
			declaredSecrets = append(declaredSecrets, s.Key)
		}
	}
	if extension.IndexJSON != nil {
		parsedIndex, err := domain.ParseExtensionIndex([]byte(*extension.IndexJSON))
		if err != nil {
			return nil, fmt.Errorf("parsing index for extension %s: %w", extension.Name, err)
		}
		index = &parsedIndex
	}

	var libFiles map[string][]byte
	if proxy != nil && proxy.ExtensionRepo != nil && extension.ID != uuid.Nil {
		storedFiles, err := proxy.ExtensionRepo.GetExtensionFiles(extension.ID)
		if err != nil {
			return nil, fmt.Errorf("loading extension files for %s: %w", extension.Name, err)
		}
		if len(storedFiles) > 0 {
			libFiles = make(map[string][]byte)
			for _, f := range storedFiles {
				if f.Kind == domain.ExtensionFileKindLib {
					libFiles[f.Path] = f.Content
				}
			}
		}
	}

	spec := extensions.PackageSpec{
		PackageID:          pkgID,
		HooksLua:           extension.HooksLua,
		RoutesLua:          extension.RoutesLua,
		LibFiles:           libFiles,
		Index:              index,
		Permissions:        permissions,
		GrantedPermissions: permissions,
		DeclaredSecrets:    declaredSecrets,
	}
	if err := ext.PreparePackage(context.Background(), proxy, options, spec); err != nil {
		return nil, fmt.Errorf("preparing extension %s: %w", extension.Name, err)
	}
	return ext, nil
}

// WithExtension loads a single packaged extension into the proxy.
// It prepares the extension's Dual-VM runtime and adds it to the proxy's extension list.
func WithExtension(extension *domain.Extension, options ...func(*extensions.Runtime) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.Extensions == nil {
			proxy.Extensions = make([]*extensions.Runtime, 0)
		}
		if _, ok := proxy.GetExtension(extension.Name); !ok {
			ext, err := preparePackagedExtensionRuntime(proxy, extension, options)
			if err != nil {
				return err
			}
			proxy.Extensions = append(proxy.Extensions, ext)
		}

		return nil
	}
}

// WithExtensions loads multiple packaged extensions into the proxy.
// It iterates through the provided extensions and prepares each one.
func WithExtensions(exts []*domain.Extension, options ...func(*extensions.Runtime) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.Extensions = make([]*extensions.Runtime, 0)
		for _, extension := range exts {
			if _, ok := proxy.GetExtension(extension.Name); !ok {
				ext, err := preparePackagedExtensionRuntime(proxy, extension, options)
				if err != nil {
					return err
				}
				proxy.Extensions = append(proxy.Extensions, ext)
			}
		}

		return nil
	}
}

// WithInterceptHandler sets OnIntercept for pending HTTP Checkpoint items.
// The handler runs synchronously, and its return error is ignored.
// A blocking handler blocks the intercepted execution.
func WithInterceptHandler(handler func(item domain.CheckpointItem) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnIntercept != nil {
			return errors.New("proxy already has an intercept handler defined")
		}
		proxy.OnIntercept = handler
		return nil
	}
}

// WithLaunchStartedHandler sets OnLaunchStarted, called once a launch is accepted.
func WithLaunchStartedHandler(handler func(domain.Launch)) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnLaunchStarted != nil {
			return errors.New("proxy already has a launch started handler defined")
		}
		proxy.OnLaunchStarted = handler
		return nil
	}
}

// WithLaunchFinishedHandler sets OnLaunchFinished, called once per launch on its terminal state.
func WithLaunchFinishedHandler(handler func(domain.Launch)) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnLaunchFinished != nil {
			return errors.New("proxy already has a launch finished handler defined")
		}
		proxy.OnLaunchFinished = handler
		return nil
	}
}

// WithLaunchConnectionOpenedHandler sets OnLaunchConnectionOpened, called once
// a launch connection is opened.
func WithLaunchConnectionOpenedHandler(handler func(domain.LaunchConnection)) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnLaunchConnectionOpened != nil {
			return errors.New("proxy already has a launch connection opened handler defined")
		}
		proxy.OnLaunchConnectionOpened = handler
		return nil
	}
}

// WithLaunchConnectionClosedHandler sets OnLaunchConnectionClosed, called once
// a launch connection transitions to closed.
func WithLaunchConnectionClosedHandler(handler func(domain.LaunchConnection)) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnLaunchConnectionClosed != nil {
			return errors.New("proxy already has a launch connection closed handler defined")
		}
		proxy.OnLaunchConnectionClosed = handler
		return nil
	}
}

// WithCheckpointAbandonedHandler sets OnCheckpointAbandoned for Checkpoint items
// dropped because their client left or their WebSocket connection closed. Its return
// error is ignored.
func WithCheckpointAbandonedHandler(handler func(item domain.CheckpointItem) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnCheckpointAbandoned != nil {
			return errors.New("proxy already has a checkpoint abandoned handler defined")
		}
		proxy.OnCheckpointAbandoned = handler
		return nil
	}
}

// WithResponseHandler takes a handler function that will be executed on each response
func WithResponseHandler(handler func(res domain.ProxyResponse) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnResponse != nil {
			return errors.New("proxy already has a response handler defined")
		}
		proxy.OnResponse = handler
		return nil
	}
}

// WithRequestHandler takes a handler function that will be executed on each Request
func WithRequestHandler(handler func(req domain.ProxyRequest) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnRequest != nil {
			return errors.New("proxy already has a request handler defined")
		}
		proxy.OnRequest = handler
		return nil
	}
}

// WithLogHandler takes a handler function that will be executed on each Log
func WithLogHandler(handler func(log domain.Log) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnLog != nil {
			return errors.New("proxy already has a log handler defined")
		}
		proxy.OnLog = handler
		return nil
	}
}

// WithWebSocketOpenHandler takes a handler function that will be executed when a WebSocket connection opens.
func WithWebSocketOpenHandler(handler func(domain.WebSocketConnection) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnWebSocketOpen != nil {
			return errors.New("proxy already has a websocket open handler defined")
		}
		proxy.OnWebSocketOpen = handler
		return nil
	}
}

// WithWebSocketMessageHandler takes a handler function that will be executed for each WebSocket message.
func WithWebSocketMessageHandler(handler func(domain.WebSocketMessage) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnWebSocketMessage != nil {
			return errors.New("proxy already has a websocket message handler defined")
		}
		proxy.OnWebSocketMessage = handler
		return nil
	}
}

// WithWebSocketProgressHandler takes a handler function that will be executed
// while a WebSocket message's frames are still arriving. It must not block.
func WithWebSocketProgressHandler(handler func(domain.WebSocketMessageProgress) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnWebSocketProgress != nil {
			return errors.New("proxy already has a websocket progress handler defined")
		}
		proxy.OnWebSocketProgress = handler
		return nil
	}
}

// WithStreamedPairStartedHandler sets OnStreamedPairStarted.
func WithStreamedPairStartedHandler(handler func(domain.StreamedPairStarted)) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnStreamedPairStarted != nil {
			return errors.New("proxy already has a streamed pair started handler defined")
		}
		proxy.OnStreamedPairStarted = handler
		return nil
	}
}

// WithStreamedPairUpdatedHandler sets OnStreamedPairUpdated.
func WithStreamedPairUpdatedHandler(handler func(domain.StreamedPairUpdated)) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnStreamedPairUpdated != nil {
			return errors.New("proxy already has a streamed pair updated handler defined")
		}
		proxy.OnStreamedPairUpdated = handler
		return nil
	}
}

// WithStreamMessageHandler sets OnStreamMessage.
func WithStreamMessageHandler(handler func(domain.StreamMessage)) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnStreamMessage != nil {
			return errors.New("proxy already has a stream message handler defined")
		}
		proxy.OnStreamMessage = handler
		return nil
	}
}

// WithStreamMessageProgressHandler sets OnStreamMessageProgress.
func WithStreamMessageProgressHandler(handler func(domain.StreamMessageProgress)) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnStreamMessageProgress != nil {
			return errors.New("proxy already has a stream message progress handler defined")
		}
		proxy.OnStreamMessageProgress = handler
		return nil
	}
}

// WithStreamedPairEndedHandler sets OnStreamedPairEnded.
func WithStreamedPairEndedHandler(handler func(domain.StreamedPairEnded)) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnStreamedPairEnded != nil {
			return errors.New("proxy already has a streamed pair ended handler defined")
		}
		proxy.OnStreamedPairEnded = handler
		return nil
	}
}

// WithWebSocketCloseHandler takes a handler function that will be executed when a WebSocket connection closes.
func WithWebSocketCloseHandler(handler func(domain.WebSocketConnection) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnWebSocketClose != nil {
			return errors.New("proxy already has a websocket close handler defined")
		}
		proxy.OnWebSocketClose = handler
		return nil
	}
}

// WithWebSocketHandshakeEndedHandler sets OnWebSocketHandshakeEnded, called
// once an upgrade that failed or was dropped has its websocket.state stored.
func WithWebSocketHandshakeEndedHandler(handler func(requestID uuid.UUID, state string)) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnWebSocketHandshakeEnded != nil {
			return errors.New("proxy already has a websocket handshake ended handler defined")
		}
		proxy.OnWebSocketHandshakeEnded = handler
		return nil
	}
}

// WithWebSocketInterceptHandler takes a handler function that will be executed when a WebSocket message is intercepted.
func WithWebSocketInterceptHandler(handler func(domain.WebSocketMessage) error) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if proxy.OnWebSocketIntercept != nil {
			return errors.New("proxy already has a websocket intercept handler defined")
		}
		proxy.OnWebSocketIntercept = handler
		return nil
	}
}

// WithTLS will configure the proxy CA based on the proxy.ConfigDir
// It also configures proxy.MarasiClientTLSConfig to trust the proxy CA.
// TODO - Check if the certificate expired
func WithTLS() func(*Proxy) error {
	return WithTLSContext(context.Background())
}

// WithTLSContext configures TLS like WithTLS and allows cancellation while
// waiting for another process to finish initializing the shared CA.
func WithTLSContext(ctx context.Context) func(*Proxy) error {
	return func(proxy *Proxy) error {
		certificate, privateKey, err := initializeCertificateAuthority(ctx, proxy.ConfigDir, proxy.Logger)
		if err != nil {
			return err
		}

		proxy.SPKIHash = getSPKIHash(certificate)
		proxy.Cert = certificate
		if err := proxy.engine.setMITM(certificate, privateKey); err != nil {
			return err
		}

		systemPool, err := x509.SystemCertPool()
		if err != nil {
			return fmt.Errorf("fetching system cert pool: %w", err)
		}
		systemPool.AddCert(certificate)
		proxy.MarasiClientTLSConfig = &tls.Config{
			RootCAs: systemPool,
		}
		return nil
	}
}

// WithDefaultRepositories is a convenience option to apply all repository implementations
// from a single provider.
func WithDefaultRepositories(repo RepositoryProvider) func(*Proxy) error {
	return func(proxy *Proxy) error {
		return proxy.WithOptions(
			WithLogRepository(repo),
			WithTrafficRepository(repo),
			WithConfigRepository(repo),
			WithStatsRepository(repo),
			WithExtensionRepository(repo),
			WithLaunchpadRepository(repo),
			WithArmoryRepository(repo),
			WithWaypointRepository(repo),
			WithReportingRepository(repo),
			WithWebSocketRepository(repo),
			WithStreamRepository(repo),
			WithProtoSchemaRepository(repo),
			WithDocumentRepository(repo),
			WithProjectRepository(repo),
			WithCheckpointRepository(repo),
			WithWorkshopRepository(repo),
			WithDBCloser(repo),
		)
	}
}

// WithDBCloser injects the database closer.
func WithDBCloser(closer io.Closer) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.DBCloser = closer
		return nil
	}
}

// WithExtensionRepository injects the extension repository implementation.
func WithExtensionRepository(repo domain.ExtensionRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.ExtensionRepo = repo
		return nil
	}
}

// WithTrafficRepository injects the traffic repository implementation.
func WithTrafficRepository(repo domain.TrafficRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.TrafficRepo = repo
		return nil
	}
}

// WithLaunchpadRepository injects the launchpad repository implementation.
func WithLaunchpadRepository(repo domain.LaunchpadRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.LaunchpadRepo = repo
		return nil
	}
}

// WithArmoryRepository injects the Armory repository implementation.
func WithArmoryRepository(repo domain.ArmoryRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.ArmoryRepo = repo
		return nil
	}
}

// WithWaypointRepository injects the waypoint repository implementation.
func WithWaypointRepository(repo domain.WaypointRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.WaypointRepo = repo
		if repo == nil {
			return nil
		}
		if err := proxy.SyncWaypoints(); err != nil {
			return fmt.Errorf("syncing waypoints: %w", err)
		}
		return nil
	}
}

// WithStatsRepository injects the stats repository implementation.
func WithStatsRepository(repo domain.StatsRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.StatsRepo = repo
		return nil
	}
}

// WithUpstreamProxyTimeout bounds how long reaching an upstream proxy and
// opening a tunnel through it may take before the request fails. The
// default is DefaultUpstreamProxyTimeout.
func WithUpstreamProxyTimeout(timeout time.Duration) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if timeout <= 0 {
			return fmt.Errorf("upstream proxy timeout must be positive, got %s", timeout)
		}
		proxy.routes.setTimeout(timeout)
		return nil
	}
}

// WithConfigRepository injects the config repository implementation.
func WithConfigRepository(repo domain.ConfigRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.ConfigRepo = repo
		return nil
	}
}

// WithLogRepository injects the log repository implementation.
func WithLogRepository(repo domain.LogRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.LogRepo = repo
		return nil
	}
}

// WithReportingRepository injects the reporting repository implementation.
func WithReportingRepository(repo domain.ReportingRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.ReportingRepo = repo
		return nil
	}
}

// WithProtoSchemaRepository injects the protobuf schema repository and
// indexes the schemas it holds.
func WithProtoSchemaRepository(repo domain.ProtoSchemaRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.ProtoSchemaRepo = repo
		proxy.loadProtoSchemas(repo)
		return nil
	}
}

// WithStreamRepository injects the stream message repository implementation.
func WithStreamRepository(repo domain.StreamRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.StreamRepo = repo
		return nil
	}
}

// WithDocumentRepository injects the document repository implementation.
func WithDocumentRepository(repo domain.DocumentRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.DocumentRepo = repo
		return nil
	}
}

// WithProjectRepository injects the project repository implementation.
func WithProjectRepository(repo domain.ProjectRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.ProjectRepo = repo
		return nil
	}
}

// WithCheckpointRepository injects the Checkpoint configuration repository implementation.
func WithCheckpointRepository(repo domain.CheckpointRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.CheckpointRepo = repo
		return nil
	}
}

// WithWorkshopRepository injects the Workshop Bench repository implementation.
func WithWorkshopRepository(repo domain.WorkshopRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.WorkshopRepo = repo
		return nil
	}
}

// WithWebSocketRepository injects the WebSocket repository implementation.
func WithWebSocketRepository(repo domain.WebSocketRepository) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.WebSocketRepo = repo
		return nil
	}
}

// WithArmory sets the Armory service exposed by the proxy.
func WithArmory(service ArmoryService) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if service == nil {
			return errors.New("armory service cannot be nil")
		}

		proxy.Armory = service
		return nil
	}
}

// WithReportGenerator injects the report generator implementation.
func WithReportGenerator(generator domain.ReportGenerator) func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.ReportGenerator = generator
		return nil
	}
}

// WithWordlistManager injects the wordlist provider implementation.
func WithWordlistManager(manager wordlist.Provider) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if manager == nil {
			return errors.New("wordlist manager cannot be nil")
		}
		proxy.WordlistManager = manager
		return nil
	}
}

// WithBrowserViewExpiry sets how long a pending browser view waits for its
// redirect to be followed. The default is 10 seconds (docs/adr/2026-10-20-a-browser-view-serves-the-stored-response-once-at-its-original-url.md).
func WithBrowserViewExpiry(expiry time.Duration) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if expiry <= 0 {
			return errors.New("browser view expiry must be positive")
		}
		proxy.browserViews.expiry = expiry
		return nil
	}
}

// WithWorkAdmission coordinates proxy traffic with service lifecycle changes.
// The boolean identifies requests made by the proxy's own client, including CONNECT.
// admit returns the work's release and the generation of the open project it
// runs in. A request is admitted for its request-side work and again for its
// response-side work, and a response admitted in another generation than its
// request skips every project-bound step (docs/adr/2026-10-17-project-switch-never-waits-on-the-network.md).
func WithWorkAdmission(admit func(context.Context, bool) (func(), uint64, error)) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if admit == nil {
			return errors.New("work admission cannot be nil")
		}
		proxy.admitWork = admit
		return nil
	}
}

// WithBasePipeline will setup the base modifier pipeline for marasi
// It will define the main Request & Response steps that will execute the
// attached modifiers and carry out the control a modifier set on the pair.
// Work is admitted for the request modifiers and again, once the response body
// has been read, for the response modifiers, never for the wait on the origin.
// If a response is dropped the client connection is taken over and closed. A
// 101 that the response chain passes is handed to the upgrade handler.
func WithBasePipeline() func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.engine.setPipeline(proxy.baseRequest, proxy.baseResponse)
		return nil
	}
}

// errNoClientConnection is returned when the proxy cannot take over the client
// connection of a pair.
var errNoClientConnection = errors.New("no client connection for the pair")

// baseRequest is the base pipeline's request step, run for every request the
// engine reads from client, including a CONNECT.
func (proxy *Proxy) baseRequest(req *http.Request, client clientHijacker, wire *wireRequest) error {
	pinned, isPinned := pinnedLaunchFromContext(req.Context())
	var internal bool
	if isPinned {
		internal = true
	} else {
		// Proxy credentials must not reach the origin or extension scripts.
		expected := "Basic " + base64.StdEncoding.EncodeToString([]byte("marasi:"+proxy.clientWorkToken))
		internal = req.Header.Get("Proxy-Authorization") == expected
		req.Header.Del("Proxy-Authorization")
	}
	// A CONNECT the engine read with a wire message was sent inside a
	// tunnel: it is a request for the tunnel's origin, not a tunnel.
	if req.Method == http.MethodConnect && wire == nil {
		if err := proxy.admitTunnel(req, internal); err != nil {
			return refuseConnection(client, err)
		}
		return nil
	}
	internal = internal || proxy.isSelfClientConnection(req.RemoteAddr)
	var (
		launchID  uuid.UUID
		launchErr error
	)
	if isPinned {
		launchID = pinned.launchID
		req.Header.Del(launchIDHeader)
	} else {
		// Only the proxy's own client may name a launch. The header never leaves the proxy.
		launchID, launchErr = uuid.Parse(req.Header.Get(launchIDHeader))
		req.Header.Del(launchIDHeader)
	}
	// The body is the wait on the client, so it is read before
	// the request side is admitted.
	bodyEnding := readRequestBody(req)
	release, generation, err := proxy.admitWork(req.Context(), internal)
	if err != nil {
		return refuseConnection(client, err)
	}
	// The wait on the origin is not project work, so the request
	// side releases its admission before the round trip (docs/adr/2026-10-17-project-switch-never-waits-on-the-network.md).
	defer release()
	pair := &Pair{requestState: requestState{
		admission:        &projectAdmission{internal: internal, generation: generation},
		client:           client,
		pinnedConnection: isPinned,
	}, RequestBodyEnding: bodyEnding, requestWire: wire}
	if internal && launchErr == nil {
		pair.requestedLaunch = launchID
	}
	*req = *req.WithContext(context.WithValue(req.Context(), pairKey{}, pair))
	proxy.watchClient(req, bodyEnding)
	pair.Request = req
	pair.ctx = req.Context()
	if wire != nil && wire.refused != nil {
		proxy.refuseRequest(pair, wire.refused)
		return nil
	}
	err = proxy.requestModifiers.Modify(proxy, pair)
	switch pair.control {
	case controlDrop:
		// The round trip answers a dropped request with an empty 200, as before.
		proxy.recordLaunchDropped(pair)
	case controlStop:
		// A stop ends only the request chain.
		pair.control = controlNone
	}
	if err != nil {
		// A Go modifier failed: the request fails closed and
		// never goes upstream half-modified.
		proxy.failRequestChain(pair, err)
	}
	proxy.writeHeldLogs(pair)
	return nil
}

// baseResponse is the base pipeline's response step, run for every response
// the engine is about to write.
func (proxy *Proxy) baseResponse(res *http.Response, wire *wireResponse) error {
	// A CONNECT that opened a tunnel has no pair, and the 200 that opens it
	// is no pair's response. A CONNECT sent inside a tunnel is a request
	// like any other.
	if res.Request.Method == http.MethodConnect && requestPair(res.Request) == nil {
		return nil
	}
	// A request the proxy answered itself (the round trip
	// returned its response) or dropped is sent as it is, with
	// no response modifier and no admission, unless the answer
	// is a proxy error response to a captured request.
	pair := requestPair(res.Request)
	if pair != nil && (pair.control == controlRespond || pair.Dropped()) {
		if !pair.capturesProxyError() {
			return nil
		}
		// A proxy error response is stored: the response chain
		// runs, and its hooks skip what Marasi made.
		pair.control = controlNone
	}
	// A launch whose client left was cancelled or interrupted. Its
	// round trip was abandoned, so it has no response to process or store.
	if _, launch := core.LaunchpadIDFromContext(res.Request.Context()); launch && res.Request.Context().Err() != nil {
		return nil
	}
	if pair == nil {
		pair = &Pair{}
	}
	loadPair(pair, res.Request, res)
	pair.responseWire = wire
	// The body is still the wait on the origin, so it is read
	// before the response side is admitted (docs/adr/2026-10-17-project-switch-never-waits-on-the-network.md).
	if err := readResponseBody(pair); err != nil {
		// No response modifier runs on a body cut short: what arrived
		// goes to the client as it arrived (h1Conn.carryPair). It is
		// still stored, with how it ended.
		proxy.captureCutShortResponse(pair)
		return err
	}
	if pair.ResponseBodyEnding == BodyTooLarge {
		markPassedThrough(pair, "response")
	}
	detachOpaqueUpgrade(pair)
	if admission := pair.admission; admission != nil {
		ctx := res.Request.Context()
		if sp := pair.stream; sp != nil {
			// A switch or a shutdown that cancels a streamed pair
			// ends this wait, so it never waits on its own block
			// (docs/adr/2026-11-21-project-switch-and-shutdown-cancel-live-streamed-pairs.md).
			var stop context.CancelFunc
			ctx, stop = sp.admissionContext(ctx)
			defer stop()
		}
		release, generation, err := proxy.admitWork(ctx, admission.internal)
		if err != nil {
			// The client left while a handoff paused admission, the
			// instance handed its project to a restart's successor,
			// or the streamed pair was cancelled.
			if pair.stream != nil {
				pair.stream.refuseResponse()
			}
			return nil
		}
		defer release()
		if generation != admission.generation {
			// The pair was captured in a project that is no longer
			// open. It stays response-less there (docs/adr/2026-10-17-project-switch-never-waits-on-the-network.md).
			return proxy.passStaleResponse(pair, res)
		}
		pair.release = release
	}
	if pair.stream != nil {
		// Admitted in its project: the streamed pair is live before
		// the admission is released, so a switch waits for it.
		pair.stream.goLive()
	}
	err := proxy.responseModifiers.Modify(proxy, pair)
	if pair.Dropped() {
		proxy.recordLaunchDropped(pair)
		proxy.markDroppedWebSocketHandshake(pair)
		if pair.client == nil {
			return errNoClientConnection
		}
		conn, _, err := pair.client.Hijack()
		if err != nil {
			return fmt.Errorf("hijacking client connection: %w", err)
		}
		if err := conn.Close(); err != nil {
			return fmt.Errorf("closing connection: %w", err)
		}
	}
	if err != nil && !pair.Dropped() {
		// A Go modifier failed: the response may be half-edited, so it
		// fails closed like a request (docs/adr/2026-11-17-go-modifier-errors-fail-closed-and-proxy-error-responses-never-go-upstream.md).
		proxy.failResponseChain(pair, err)
		*res = *pair.Response
		return nil
	}
	// A 101 is handed off only once the whole chain has run, so the
	// pair is captured. A chain stopped early (a pair out of scope)
	// still relays an opaque upgrade, which records nothing.
	if err == nil && (pair.control == controlNone || pair.control == controlStop) {
		return proxy.handOffUpgrade(pair)
	}
	return err
}

// responseBodyEndingMetadataKey is the metadata field that records a response
// body that did not arrive whole, as BodyEnding's words.
const responseBodyEndingMetadataKey = "response_body_ending"

// captureCutShortResponse stores what arrived of a response whose body the
// origin cut short, with metadata.response_body_ending, when its request was
// stored. It is admitted as project work like any response.
func (proxy *Proxy) captureCutShortResponse(pair *Pair) {
	if pair.ID == uuid.Nil || !pair.requestCaptured || pair.OutOfScope {
		return
	}
	if admission := pair.admission; admission != nil {
		release, generation, err := proxy.admitWork(pair.Request.Context(), admission.internal)
		if err != nil {
			return
		}
		defer release()
		if generation != admission.generation {
			return
		}
	}
	// The view's body fails after what arrived; capture stores only that.
	arrived, _ := io.ReadAll(pair.Response.Body)
	pair.Response.Body = io.NopCloser(bytes.NewReader(arrived))
	pair.Timing.Responded = time.Now()
	if pair.Metadata == nil {
		pair.Metadata = make(map[string]any)
	}
	pair.Metadata[responseBodyEndingMetadataKey] = pair.ResponseBodyEnding.String()
	if err := WriteResponseModifier(proxy, pair); err != nil {
		log.Printf("capturing a cut-short response: %v", err)
	}
}

// refuseConnection ends the client connection of a refused request. The
// engine sends a request upstream, or opens a tunnel, even when the request
// step fails, so a refusal closes the connection instead.
func refuseConnection(client clientHijacker, err error) error {
	conn, _, hijackErr := client.Hijack()
	if hijackErr != nil {
		return errors.Join(err, fmt.Errorf("hijacking client connection: %w", hijackErr))
	}
	return errors.Join(err, conn.Close())
}

// projectAdmission is how a request was admitted: whether by the proxy's own
// client, and in which generation of the open project.
type projectAdmission struct {
	internal   bool
	generation uint64
}

// passStaleResponse passes a response whose pair belongs to a project that is
// no longer open straight to the client. An upgrade, or a streamed response,
// cannot be relayed without recording it, so it is refused instead: neither
// is carried, hooked or stored in the project now open.
func (proxy *Proxy) passStaleResponse(pair *Pair, res *http.Response) error {
	if sp := pair.stream; sp != nil && sp.streams(domain.StreamDirectionResponse) {
		sp.refuseResponse()
		pair.fromMarasi = true
		refuseStaleResponse(res, "the open project changed while the streamed response's head was in flight\n")
		return nil
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		return nil
	}
	if pair.upgradeUpstream != nil {
		pair.upgradeUpstream.Close()
		pair.upgradeUpstream = nil
	}
	refuseStaleResponse(res, "the open project changed while the upgrade handshake was in flight\n")
	return nil
}

// refuseStaleResponse replaces res with Marasi's 502 naming why the response
// is not relayed, and closes the connection after it.
func refuseStaleResponse(res *http.Response, body string) {
	if res.Body != nil {
		res.Body.Close()
	}
	*res = http.Response{
		Status:        http.StatusText(http.StatusBadGateway),
		StatusCode:    http.StatusBadGateway,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {"text/plain; charset=utf-8"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Close:         true,
		Request:       res.Request,
	}
}

// WithDefaultModifierPipeline adds the default request and response modifiers.
// They run in the order they are added below. The base pipeline has already
// buffered the response body.
func WithDefaultModifierPipeline() func(*Proxy) error {
	return func(proxy *Proxy) error {
		proxy.AddRequestPairModifier(MarasiPagesModifier)
		proxy.AddRequestPairModifier(PreventLoopModifier)
		proxy.AddRequestPairModifier(SetupRequestModifier)
		proxy.AddRequestPairModifier(ScopeRequestModifier)
		proxy.AddRequestPairModifier(OverrideWaypointsModifier)
		proxy.AddRequestPairModifier(ExtensionsRequestModifier)
		proxy.AddRequestPairModifier(CheckpointRequestModifier)
		proxy.AddRequestPairModifier(WebSocketOffersModifier)
		proxy.AddRequestPairModifier(WriteRequestModifier)

		proxy.AddResponsePairModifier(ResponseFilterModifier)
		proxy.AddResponsePairModifier(WebSocketPrepareModifier)
		proxy.AddResponsePairModifier(CompressedResponseModifier)
		proxy.AddResponsePairModifier(ExtensionsResponseModifier)
		proxy.AddResponsePairModifier(CheckpointResponseModifier)
		proxy.AddResponsePairModifier(WebSocketNegotiationModifier)
		proxy.AddResponsePairModifier(WriteResponseModifier)
		proxy.SetUpgradeHandler(WebSocketUpgradeHandler)
		return nil
	}

}

// WithLogger sets the structured logger for the proxy.
// It performs a nil check to ensure the proxy always has a valid logger.
func WithLogger(logger *slog.Logger) func(*Proxy) error {
	return func(proxy *Proxy) error {
		if logger != nil {
			proxy.Logger = logger
		}
		return nil
	}
}
