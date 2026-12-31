package marasi

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/tfkr-ae/marasi/chrome"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/filelock"
	"github.com/tfkr-ae/marasi/internal/filename"
	"github.com/tfkr-ae/marasi/internal/update"
	"github.com/tfkr-ae/marasi/localstore"
)

type Config struct {
	ConfigDir      string              `mapstructure:"config_dir"` // Current config dir
	DesktopOS      string              `mapstructure:"desktop_os"` // Operating system identifier
	ChromeDirs     []chrome.PathConfig `mapstructure:"chrome_dirs"`
	ChromeProfiles []string            `mapstructure:"chrome_profiles"`
	// WebSocketMaxMessageSize is the per-message WebSocket size limit in
	// bytes, kept in marasi.db. Zero or unset means
	// websocket.DefaultMaxMessageSize (64 MiB). A negative value is rejected
	// when the config loads.
	WebSocketMaxMessageSize int64 `mapstructure:"websocket_max_message_size"`
	// StreamMaxMessageSize is the per-message limit of a streamed pair's
	// stream messages in bytes, kept in marasi.db. Zero or unset means
	// stream.DefaultMaxMessageSize (64 MiB). A negative value is rejected
	// when the config loads.
	StreamMaxMessageSize int64 `mapstructure:"stream_max_message_size"`
	// BodyThreshold is the size in bytes past which an ordinary pair's body
	// is forwarded as it arrives instead of read whole, kept in marasi.db.
	// Zero or unset means DefaultBodyThreshold (64 MiB). A negative value is
	// rejected when the config loads.
	BodyThreshold int64 `mapstructure:"body_threshold"`
	// Documents configures per-item size limits and per-owner storage quotas
	// for project documents in marasi.db. Zero or unset fields use their
	// defaults; negative values are rejected when the config loads.
	Documents DocumentsConfig `mapstructure:"documents"`
	// Updates is the update settings section stored in marasi.db.
	Updates UpdatesConfig `mapstructure:"updates"`
	// UpstreamProxies is the machine's upstream proxy list stored in
	// marasi.db. Entries are checked when they are added or updated, not when
	// the config loads, so a broken legacy entry fails only the route that
	// uses it.
	UpstreamProxies []UpstreamProxyConfig `mapstructure:"upstream_proxies"`
	// GlobalScopeRules are the machine's global scope rules stored in
	// marasi.db. Every project opened with this config carries a copy of each.
	GlobalScopeRules []GlobalScopeRuleConfig `mapstructure:"global_scope_rules"`
	// GivenBuiltinScopeRules are the ids of the built-in global scope rules
	// this config has ever been given, stored in marasi.db. A built-in whose
	// id is here is not added again.
	GivenBuiltinScopeRules []string `mapstructure:"given_builtin_scope_rules"`
}

// DocumentsConfig overrides size limits and per-owner quotas for project
// documents in marasi.db. Zero or unset fields use their defaults.
type DocumentsConfig struct {
	MaxBodyBytes        int64 `mapstructure:"max_body_bytes" json:"max_body_bytes" yaml:"max_body_bytes"`
	MaxAttachmentBytes  int64 `mapstructure:"max_attachment_bytes" json:"max_attachment_bytes" yaml:"max_attachment_bytes"`
	ExtensionQuotaBytes int64 `mapstructure:"rig_quota_bytes" json:"rig_quota_bytes" yaml:"rig_quota_bytes"`
	ExtensionMaxCount   int64 `mapstructure:"rig_max_count" json:"rig_max_count" yaml:"rig_max_count"`
	ClientQuotaBytes    int64 `mapstructure:"client_quota_bytes" json:"client_quota_bytes" yaml:"client_quota_bytes"`
}

// Effective returns the document limits resolved with defaults for any zero
// fields.
func (d DocumentsConfig) Effective() domain.DocumentLimits {
	return domain.DocumentLimits{
		MaxBodyBytes:        d.MaxBodyBytes,
		MaxAttachmentBytes:  d.MaxAttachmentBytes,
		ExtensionQuotaBytes: d.ExtensionQuotaBytes,
		ExtensionMaxCount:   d.ExtensionMaxCount,
		ClientQuotaBytes:    d.ClientQuotaBytes,
	}.Effective()
}

// DocumentLimits returns the effective project document size limits and
// per-owner quotas from the loaded machine configuration, falling back to
// defaults for any unset or zero fields.
func (proxy *Proxy) DocumentLimits() domain.DocumentLimits {
	if proxy == nil {
		return domain.DefaultDocumentLimits()
	}
	if settings := proxy.machineSettings.Load(); settings != nil {
		return settings.Documents.Effective()
	}
	if proxy.Config == nil {
		return domain.DefaultDocumentLimits()
	}
	return proxy.Config.Documents.Effective()
}

// UpdatesConfig is how the installed build looks for updates.
type UpdatesConfig struct {
	// Channel is update.Release or update.Nightly. Empty means the channel
	// of the installed build.
	Channel update.Channel `mapstructure:"channel"`
	// AutoCheck turns automatic update checks on or off. Unset means on.
	AutoCheck *bool `mapstructure:"auto_check"`
}

// AutoCheckEnabled reports whether automatic update checks are on.
func (u UpdatesConfig) AutoCheckEnabled() bool {
	return u.AutoCheck == nil || *u.AutoCheck
}

// validate rejects values the loaded configuration cannot use.
func (cfg *Config) validate() error {
	if err := cfg.MachineSettings().Validate(); err != nil {
		return err
	}
	if cfg.Updates.Channel != "" {
		if _, err := update.ParseChannel(string(cfg.Updates.Channel)); err != nil {
			return fmt.Errorf("updates.channel is %q: use release or nightly", cfg.Updates.Channel)
		}
	}
	return nil
}

// SetUpdateChannel saves channel as updates.channel in marasi.db.
func (cfg *Config) SetUpdateChannel(channel update.Channel) error {
	if _, err := update.ParseChannel(string(channel)); err != nil {
		return err
	}
	err := withConfigStore(context.Background(), cfg.ConfigDir, func(store *localstore.Store) error {
		return store.SetUpdateChannel(context.Background(), channel)
	})
	if err != nil {
		return fmt.Errorf("saving configuration: %w", err)
	}
	cfg.Updates.Channel = channel
	return nil
}

// SetUpdateAutoCheck saves whether automatic update checks are enabled in
// marasi.db.
func (cfg *Config) SetUpdateAutoCheck(enabled bool) error {
	err := withConfigStore(context.Background(), cfg.ConfigDir, func(store *localstore.Store) error {
		return store.SetUpdateAutoCheck(context.Background(), enabled)
	})
	if err != nil {
		return fmt.Errorf("saving configuration: %w", err)
	}
	value := enabled
	cfg.Updates.AutoCheck = &value
	return nil
}

// AddChromeProfile adds a chrome profile to the configuration.
func (cfg *Config) AddChromeProfile(name string) error {
	profileName := strings.TrimSpace(name)

	if profileName == "" {
		return errors.New("invalid profile name: cannot be empty")
	}

	if !filepath.IsLocal(profileName) {
		return errors.New("invalid profile name: absolute paths and parent directory references are not allowed")
	}

	if filepath.Base(profileName) != profileName {
		return errors.New("invalid profile name: subdirectories are not allowed")
	}

	if !filename.ValidDir(profileName) {
		return fmt.Errorf("invalid profile name %q: it does not name a directory of its own", profileName)
	}

	var profiles []string
	err := withConfigStore(context.Background(), cfg.ConfigDir, func(store *localstore.Store) error {
		var addErr error
		profiles, addErr = store.AddChromeProfile(context.Background(), profileName)
		if errors.Is(addErr, localstore.ErrAlreadyExists) {
			return fmt.Errorf("chrome profile %q already exists", profileName)
		}
		return addErr
	})
	if err != nil {
		return err
	}
	cfg.ChromeProfiles = profiles

	return nil
}

// DeleteChromeProfile deletes a chrome profile from the configuration
// and removes its profile directory from disk. A listed name that
// AddChromeProfile would refuse has no directory of its own, so only its entry
// is deleted.
func (cfg *Config) DeleteChromeProfile(name string) error {
	var profiles []string
	err := withConfigStore(context.Background(), cfg.ConfigDir, func(store *localstore.Store) error {
		current, err := store.ListChromeProfiles(context.Background())
		if err != nil {
			return err
		}
		profileName := name
		if !slices.Contains(current, profileName) {
			profileName = strings.TrimSpace(name)
		}
		if !slices.Contains(current, profileName) {
			return fmt.Errorf("chrome profile %q does not exist", profileName)
		}
		if err := RemoveChromeProfileDir(cfg.ConfigDir, profileName); err != nil {
			return fmt.Errorf("deleting chrome profile directory: %w", err)
		}
		profiles, err = store.DeleteChromeProfile(context.Background(), profileName)
		if errors.Is(err, localstore.ErrNotFound) {
			return fmt.Errorf("chrome profile %q does not exist", profileName)
		}
		return err
	})
	if err != nil {
		return err
	}
	cfg.ChromeProfiles = profiles

	return nil
}

// RemoveChromeProfileDir removes a Chrome profile's user-data directory under
// configDir/chrome_profiles only when profileName is a single valid directory
// name spelled exactly like the directory on disk. A file system that ignores
// case opens pentest for the path PENTEST, so removing by path alone could
// delete another profile's data.
func RemoveChromeProfileDir(configDir, profileName string) error {
	if !filename.ValidDir(profileName) || profileName != strings.TrimSpace(profileName) {
		return nil
	}
	profilesDir := filepath.Join(configDir, "chrome_profiles")
	entries, err := os.ReadDir(profilesDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == profileName {
			return os.RemoveAll(filepath.Join(profilesDir, profileName))
		}
	}
	return nil
}

func (cfg *Config) AddChromePath(path, os string) error {
	if path == "" {
		return errors.New("invalid chrome path: cannot be empty")
	}
	switch os {
	case "darwin", "linux", "windows":
		chromePath := chrome.PathConfig{OS: os, Path: path}
		var paths []chrome.PathConfig
		err := withConfigStore(context.Background(), cfg.ConfigDir, func(store *localstore.Store) error {
			var addErr error
			paths, addErr = store.AddChromePath(context.Background(), chromePath)
			if errors.Is(addErr, localstore.ErrAlreadyExists) {
				return fmt.Errorf("chrome path for %s %q already exists", os, path)
			}
			return addErr
		})
		if err != nil {
			return err
		}
		cfg.ChromeDirs = paths
	default:
		return errors.New("invalid os string")
	}
	return nil
}

func (cfg *Config) DeleteChromePath(path, os string) error {
	chromePath := chrome.PathConfig{OS: os, Path: path}
	var paths []chrome.PathConfig
	err := withConfigStore(context.Background(), cfg.ConfigDir, func(store *localstore.Store) error {
		var delErr error
		paths, delErr = store.DeleteChromePath(context.Background(), chromePath)
		if errors.Is(delErr, localstore.ErrNotFound) {
			return fmt.Errorf("chrome path for %s %q does not exist", os, path)
		}
		return delErr
	})
	if err != nil {
		return err
	}
	cfg.ChromeDirs = paths
	return nil
}

// ReloadChrome rereads machine configuration into cfg.
func (cfg *Config) ReloadChrome() error {
	loaded, err := ReadConfig(cfg.ConfigDir)
	if err != nil {
		return err
	}
	loaded.DesktopOS = cfg.DesktopOS
	*cfg = *loaded
	return nil
}

// ReadConfig reads machine configuration from marasi.db in configDir into a
// new Config without touching any loaded one. When an unmigrated
// marasi_config.yaml or update_check.json is present, opening marasi.db
// imports it once atomically.
func ReadConfig(configDir string) (*Config, error) {
	return ReadConfigContext(context.Background(), configDir)
}

// ReadConfigContext reads machine configuration from marasi.db in configDir.
func ReadConfigContext(ctx context.Context, configDir string) (*Config, error) {
	var snap localstore.MachineConfigSnapshot
	err := withConfigStore(ctx, configDir, func(store *localstore.Store) error {
		var readErr error
		snap, readErr = store.ReadMachineConfig(ctx)
		return readErr
	})
	if err != nil {
		return nil, err
	}
	loaded := configFromSnapshot(configDir, snap)
	if err := loaded.validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	return loaded, nil
}

func configFromSnapshot(configDir string, snap localstore.MachineConfigSnapshot) *Config {
	autoCheck := snap.Updates.AutoCheck
	proxies := make([]UpstreamProxyConfig, len(snap.UpstreamProxies))
	for i, entry := range snap.UpstreamProxies {
		proxies[i] = UpstreamProxyConfig{Name: entry.Name, URL: entry.URL, CA: entry.CA}
	}
	rules := globalScopeRulesFromRecords(snap.GlobalScopeRules)
	paths := snap.ChromePaths
	if paths == nil {
		paths = []chrome.PathConfig{}
	}
	profiles := snap.ChromeProfiles
	if profiles == nil {
		profiles = []string{}
	}
	given := snap.GivenBuiltinScopeRules
	if given == nil {
		given = []string{}
	}
	return &Config{
		ConfigDir:               configDir,
		DesktopOS:               runtime.GOOS,
		ChromeDirs:              paths,
		ChromeProfiles:          profiles,
		WebSocketMaxMessageSize: snap.Settings.WebSocketMaxMessageSize,
		StreamMaxMessageSize:    snap.Settings.StreamMaxMessageSize,
		BodyThreshold:           snap.Settings.BodyThreshold,
		Documents: DocumentsConfig{
			MaxBodyBytes:        snap.Settings.DocumentsMaxBodyBytes,
			MaxAttachmentBytes:  snap.Settings.DocumentsMaxAttachmentBytes,
			ExtensionQuotaBytes: snap.Settings.DocumentsRigQuotaBytes,
			ExtensionMaxCount:   snap.Settings.DocumentsRigMaxCount,
			ClientQuotaBytes:    snap.Settings.DocumentsClientQuotaBytes,
		},
		Updates: UpdatesConfig{
			Channel:   snap.Updates.Channel,
			AutoCheck: &autoCheck,
		},
		UpstreamProxies:        proxies,
		GlobalScopeRules:       rules,
		GivenBuiltinScopeRules: given,
	}
}

func withConfigStore(ctx context.Context, configDir string, fn func(*localstore.Store) error) error {
	store, err := localstore.Open(ctx, configDir)
	if err != nil {
		return err
	}
	fnErr := fn(store)
	closeErr := store.Close()
	if fnErr != nil {
		return fnErr
	}
	return closeErr
}

// getSPKIHash computes the SHA-256 hash of the certificate's Subject Public Key Info
// and returns it as a base64-encoded string.
func getSPKIHash(cert *x509.Certificate) string {
	spkiHash := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return base64.StdEncoding.EncodeToString(spkiHash[:])
}

func initializeCertificateAuthority(ctx context.Context, configDir string, logger *slog.Logger) (certificate *x509.Certificate, privateKey any, resultErr error) {
	lock, err := acquireCertificateLock(ctx, configDir)
	if err != nil {
		return nil, nil, fmt.Errorf("acquiring certificate lock: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, wrapCertificateError("releasing certificate lock", releaseCertificateLock(lock)))
	}()

	certExists, err := fileExists(filepath.Join(configDir, certFile))
	if err != nil {
		return nil, nil, err
	}
	keyExists, err := fileExists(filepath.Join(configDir, keyFile))
	if err != nil {
		return nil, nil, err
	}
	if certExists && keyExists {
		logger.Info("Loading existing certificate")
		certificate, privateKey, err = loadCertAndKey(configDir)
		if err != nil {
			return nil, nil, fmt.Errorf("loading cert and key from disk: %w", err)
		}
		return certificate, privateKey, nil
	}

	logger.Info("Certificate does not exist, creating a new one")
	certificate, privateKey, err = newCertificateAuthority("Marasi", "Marasi Authority", caValidity)
	if err != nil {
		return nil, nil, fmt.Errorf("creating new certificate authority: %w", err)
	}
	if err := saveCertAndKey(certificate, privateKey, configDir); err != nil {
		return nil, nil, fmt.Errorf("saving cert and key to disk: %w", err)
	}
	return certificate, privateKey, nil
}

// The CA certificate Marasi makes is the one Martian's mitm.NewAuthority
// made, so its shape stays: an RSA key of caKeyBits, a random serial below
// 2^caSerialBits, and caValidity either side of now.
const (
	caValidity   = 3 * 365 * 24 * time.Hour
	caKeyBits    = 2048
	caSerialBits = 160
)

// newCertificateAuthority makes a self-signed CA certificate and its RSA 2048
// key, valid from validity ago until validity from now. It makes the same
// certificate Martian's mitm.NewAuthority made, so a CA from either is the same
// to the browsers that trust it.
func newCertificateAuthority(name, organization string, validity time.Duration) (*x509.Certificate, *rsa.PrivateKey, error) {
	privateKey, err := rsa.GenerateKey(rand.Reader, caKeyBits)
	if err != nil {
		return nil, nil, err
	}
	publicKey, err := x509.MarshalPKIXPublicKey(privateKey.Public())
	if err != nil {
		return nil, nil, err
	}
	// RFC 5280 4.2.1.2 method (1) takes the SHA-1 of the whole encoded key.
	keyID := sha1.Sum(publicKey)
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), caSerialBits))
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   name,
			Organization: []string{organization},
		},
		SubjectKeyId:          keyID[:],
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		NotBefore:             now.Add(-validity),
		NotAfter:              now.Add(validity),
		DNSNames:              []string{name},
		IsCA:                  true,
	}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, privateKey.Public(), privateKey)
	if err != nil {
		return nil, nil, err
	}
	certificate, err := x509.ParseCertificate(raw)
	if err != nil {
		return nil, nil, err
	}
	return certificate, privateKey, nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("checking certificate file %s: %w", path, err)
}

func acquireCertificateLock(ctx context.Context, configDir string) (*os.File, error) {
	return filelock.Acquire(ctx, filepath.Join(configDir, "certificate.lock"), "certificate")
}

func releaseCertificateLock(lock *os.File) error {
	return errors.Join(filelock.Unlock(lock), lock.Close())
}

func wrapCertificateError(action string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", action, err)
}

func saveCertAndKey(certificate *x509.Certificate, privateKey any, configDir string) error {
	privateKeyBytes, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return fmt.Errorf("unable to marshal private key: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKeyBytes})

	certTemp, err := writeCertificateTemp(configDir, ".marasi-cert-*.tmp", certPEM)
	if err != nil {
		return err
	}
	defer os.Remove(certTemp)
	keyTemp, err := writeCertificateTemp(configDir, ".marasi-key-*.tmp", keyPEM)
	if err != nil {
		return err
	}
	defer os.Remove(keyTemp)

	certPath := filepath.Join(configDir, certFile)
	keyPath := filepath.Join(configDir, keyFile)
	if err := removeCertificatePair(certPath, keyPath); err != nil {
		return err
	}
	if err := os.Rename(certTemp, certPath); err != nil {
		return fmt.Errorf("publishing certificate: %w", err)
	}
	if err := os.Rename(keyTemp, keyPath); err != nil {
		return fmt.Errorf("publishing private key: %w", err)
	}
	return nil
}

func writeCertificateTemp(configDir, pattern string, contents []byte) (_ string, resultErr error) {
	file, err := os.CreateTemp(configDir, pattern)
	if err != nil {
		return "", fmt.Errorf("creating temporary certificate file: %w", err)
	}
	tempPath := file.Name()
	defer func() {
		resultErr = errors.Join(resultErr, wrapCertificateError("closing temporary certificate file", file.Close()))
		if resultErr != nil {
			os.Remove(tempPath)
		}
	}()
	if _, err := file.Write(contents); err != nil {
		return "", fmt.Errorf("writing temporary certificate file: %w", err)
	}
	if err := file.Sync(); err != nil {
		return "", fmt.Errorf("syncing temporary certificate file: %w", err)
	}
	return tempPath, nil
}

func removeCertificatePair(paths ...string) error {
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing incomplete certificate file %s: %w", path, err)
		}
	}
	return nil
}

func loadCertAndKey(configDir string) (*x509.Certificate, interface{}, error) {
	certPath := filepath.Join(configDir, certFile)
	keyPath := filepath.Join(configDir, keyFile)
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read cert file: %w", err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, nil, fmt.Errorf("failed to decode cert PEM block")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse certificate: %w", err)
	}

	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read key file: %w", err)
	}
	block, _ = pem.Decode(keyPEM)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, nil, fmt.Errorf("failed to decode key PEM block")
	}
	privateKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse private key: %w", err)
	}
	signer, ok := privateKey.(crypto.Signer)
	if !ok {
		return nil, nil, errors.New("private key cannot sign certificates")
	}
	certPublicKey, err := x509.MarshalPKIXPublicKey(certificate.PublicKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal certificate public key: %w", err)
	}
	privatePublicKey, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal private key public key: %w", err)
	}
	if !bytes.Equal(certPublicKey, privatePublicKey) {
		return nil, nil, errors.New("certificate and private key do not match")
	}

	return certificate, privateKey, nil
}
