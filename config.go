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

	"github.com/spf13/viper"
	"github.com/tfkr-ae/marasi/chrome"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/filelock"
	"github.com/tfkr-ae/marasi/internal/filename"
	"github.com/tfkr-ae/marasi/internal/update"
)

type Config struct {
	viper          *viper.Viper
	ConfigDir      string              `mapstructure:"config_dir"` // Current config dir
	DesktopOS      string              `mapstructure:"desktop_os"` // Operating system identifier
	ChromeDirs     []chrome.PathConfig `mapstructure:"chrome_dirs"`
	ChromeProfiles []string            `mapstructure:"chrome_profiles"`
	// WebSocketMaxMessageSize is the per-message WebSocket size limit in
	// bytes, set by websocket_max_message_size in marasi_config.yaml. Zero or
	// unset means websocket.DefaultMaxMessageSize (64 MiB). A negative value
	// is rejected when the config loads.
	WebSocketMaxMessageSize int64 `mapstructure:"websocket_max_message_size"`
	// StreamMaxMessageSize is the per-message limit of a streamed pair's
	// stream messages in bytes, set by stream_max_message_size in
	// marasi_config.yaml. Zero or unset means stream.DefaultMaxMessageSize
	// (64 MiB). A negative value is rejected when the config loads.
	StreamMaxMessageSize int64 `mapstructure:"stream_max_message_size"`
	// BodyThreshold is the size in bytes past which an ordinary pair's body
	// is forwarded as it arrives instead of read whole, set by
	// body_threshold in marasi_config.yaml. Zero or unset means
	// DefaultBodyThreshold (64 MiB). A negative value is rejected when the
	// config loads.
	BodyThreshold int64 `mapstructure:"body_threshold"`
	// Documents is the documents section of marasi_config.yaml, configuring
	// per-item size limits and per-owner storage quotas for project documents.
	// Zero or unset fields use their defaults; negative values are rejected
	// when the config loads.
	Documents DocumentsConfig `mapstructure:"documents"`
	// Updates is the updates section of marasi_config.yaml.
	Updates UpdatesConfig `mapstructure:"updates"`
	// UpstreamProxies is the machine's upstream proxy list, the
	// upstream_proxies section of marasi_config.yaml. Entries are checked
	// when they are added or updated, not when the file loads, so a bad hand
	// edit fails only the route that uses it.
	UpstreamProxies []UpstreamProxyConfig `mapstructure:"upstream_proxies"`
	// GlobalScopeRules are the machine's global scope rules, the
	// global_scope_rules section of marasi_config.yaml. Every project opened
	// with this config carries a copy of each.
	GlobalScopeRules []GlobalScopeRuleConfig `mapstructure:"global_scope_rules"`
	// GivenBuiltinScopeRules are the ids of the built-in global scope rules
	// this config has ever been given, the given_builtin_scope_rules section
	// of marasi_config.yaml. A built-in whose id is here is not added again.
	GivenBuiltinScopeRules []string `mapstructure:"given_builtin_scope_rules"`
}

// DocumentsConfig overrides size limits and per-owner quotas for project
// documents in marasi_config.yaml. Zero or unset fields use their defaults.
type DocumentsConfig struct {
	MaxBodyBytes        int64 `mapstructure:"max_body_bytes"`
	MaxAttachmentBytes  int64 `mapstructure:"max_attachment_bytes"`
	ExtensionQuotaBytes int64 `mapstructure:"extension_quota_bytes"`
	ExtensionMaxCount   int64 `mapstructure:"extension_max_count"`
	ClientQuotaBytes    int64 `mapstructure:"client_quota_bytes"`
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
	if proxy == nil || proxy.Config == nil {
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
	if cfg.WebSocketMaxMessageSize < 0 {
		return fmt.Errorf("websocket_max_message_size is %d: use 0 for the 64 MiB default or a positive number of bytes", cfg.WebSocketMaxMessageSize)
	}
	if cfg.StreamMaxMessageSize < 0 {
		return fmt.Errorf("stream_max_message_size is %d: use 0 for the 64 MiB default or a positive number of bytes", cfg.StreamMaxMessageSize)
	}
	if cfg.BodyThreshold < 0 {
		return fmt.Errorf("body_threshold is %d: use 0 for the 64 MiB default or a positive number of bytes", cfg.BodyThreshold)
	}
	if cfg.Documents.MaxBodyBytes < 0 {
		return fmt.Errorf("documents.max_body_bytes is %d: use 0 for the 5 MiB default or a positive number of bytes", cfg.Documents.MaxBodyBytes)
	}
	if cfg.Documents.MaxAttachmentBytes < 0 {
		return fmt.Errorf("documents.max_attachment_bytes is %d: use 0 for the 20 MiB default or a positive number of bytes", cfg.Documents.MaxAttachmentBytes)
	}
	if cfg.Documents.ExtensionQuotaBytes < 0 {
		return fmt.Errorf("documents.extension_quota_bytes is %d: use 0 for the 50 MiB default or a positive number of bytes", cfg.Documents.ExtensionQuotaBytes)
	}
	if cfg.Documents.ExtensionMaxCount < 0 {
		return fmt.Errorf("documents.extension_max_count is %d: use 0 for the 1000 default or a positive count", cfg.Documents.ExtensionMaxCount)
	}
	if cfg.Documents.ClientQuotaBytes < 0 {
		return fmt.Errorf("documents.client_quota_bytes is %d: use 0 for unlimited or a positive number of bytes", cfg.Documents.ClientQuotaBytes)
	}
	if cfg.Updates.Channel != "" {
		if _, err := update.ParseChannel(string(cfg.Updates.Channel)); err != nil {
			return fmt.Errorf("updates.channel is %q: use release or nightly", cfg.Updates.Channel)
		}
	}
	return nil
}

// SetUpdateChannel saves channel as updates.channel. Callers hold the
// config lock and reread first (docs/adr/2026-10-06-chrome-config-lock-reread.md).
func (cfg *Config) SetUpdateChannel(channel update.Channel) error {
	if _, err := update.ParseChannel(string(channel)); err != nil {
		return err
	}
	previous := cfg.viper.Get("updates.channel")
	cfg.viper.Set("updates.channel", string(channel))
	if err := cfg.viper.WriteConfig(); err != nil {
		cfg.viper.Set("updates.channel", previous)
		return fmt.Errorf("failed to save configuration: %w", err)
	}
	cfg.Updates.Channel = channel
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

	if slices.Contains(cfg.ChromeProfiles, profileName) {
		return fmt.Errorf("chrome profile %q already exists", profileName)
	}

	profiles := append(slices.Clone(cfg.ChromeProfiles), profileName)
	cfg.viper.Set("chrome_profiles", profiles)

	if err := cfg.viper.WriteConfig(); err != nil {
		cfg.viper.Set("chrome_profiles", cfg.ChromeProfiles)
		return fmt.Errorf("failed to save configuration: %w", err)
	}
	cfg.ChromeProfiles = profiles

	return nil
}

// DeleteChromeProfile deletes a chrome profile from the configuration
// and removes its profile directory from disk. A listed name that
// AddChromeProfile would refuse has no directory of its own, so only its entry
// is deleted.
func (cfg *Config) DeleteChromeProfile(name string) error {
	profileName := name
	if !slices.Contains(cfg.ChromeProfiles, profileName) {
		profileName = strings.TrimSpace(name)
	}

	if !slices.Contains(cfg.ChromeProfiles, profileName) {
		return fmt.Errorf("chrome profile %q does not exist", profileName)
	}

	if err := cfg.removeChromeProfileDir(profileName); err != nil {
		return fmt.Errorf("failed to delete chrome profile directory: %w", err)
	}

	profiles := slices.DeleteFunc(slices.Clone(cfg.ChromeProfiles), func(profile string) bool {
		return profile == profileName
	})

	cfg.viper.Set("chrome_profiles", profiles)

	if err := cfg.viper.WriteConfig(); err != nil {
		cfg.viper.Set("chrome_profiles", cfg.ChromeProfiles)
		return fmt.Errorf("failed to save configuration: %w", err)
	}
	cfg.ChromeProfiles = profiles

	return nil
}

// removeChromeProfileDir removes the profile's directory only when an entry of
// chrome_profiles is spelled exactly like the profile. A file system that
// ignores case opens pentest for the path PENTEST, so removing by path alone
// could delete another profile's data.
func (cfg *Config) removeChromeProfileDir(profileName string) error {
	if !filename.ValidDir(profileName) || profileName != strings.TrimSpace(profileName) {
		return nil
	}
	profilesDir := filepath.Join(cfg.ConfigDir, "chrome_profiles")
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
		if slices.Contains(cfg.ChromeDirs, chromePath) {
			return fmt.Errorf("chrome path for %s %q already exists", os, path)
		}
		paths := append(slices.Clone(cfg.ChromeDirs), chromePath)
		cfg.viper.Set("chrome_dirs", paths)
		if err := cfg.viper.WriteConfig(); err != nil {
			cfg.viper.Set("chrome_dirs", cfg.ChromeDirs)
			return fmt.Errorf("failed to save configuration: %w", err)
		}
		cfg.ChromeDirs = paths
	default:
		return errors.New("invalid os string")
	}
	return nil
}

func (cfg *Config) DeleteChromePath(path, os string) error {
	chromePath := chrome.PathConfig{OS: os, Path: path}
	if !slices.Contains(cfg.ChromeDirs, chromePath) {
		return fmt.Errorf("chrome path for %s %q does not exist", os, path)
	}
	paths := slices.DeleteFunc(slices.Clone(cfg.ChromeDirs), func(c chrome.PathConfig) bool {
		return c.OS == chromePath.OS && c.Path == chromePath.Path
	})
	cfg.viper.Set("chrome_dirs", paths)
	if err := cfg.viper.WriteConfig(); err != nil {
		cfg.viper.Set("chrome_dirs", cfg.ChromeDirs)
		return fmt.Errorf("failed to save configuration: %w", err)
	}
	cfg.ChromeDirs = paths
	return nil
}

// ReloadChrome rereads machine Chrome configuration into cfg.
func (cfg *Config) ReloadChrome() error {
	loaded, err := ReadConfig(cfg.ConfigDir)
	if err != nil {
		return err
	}
	loaded.DesktopOS = cfg.DesktopOS
	*cfg = *loaded
	return nil
}

// ReadConfig reads marasi_config.yaml in configDir into a new Config without
// touching any loaded one. Callers that share the file with other instances
// hold the config lock while they read and write (docs/adr/2026-10-06-chrome-config-lock-reread.md).
func ReadConfig(configDir string) (*Config, error) {
	config := viper.New()
	config.SetConfigFile(filepath.Join(configDir, "marasi_config.yaml"))
	config.SetConfigType("yaml")
	config.SetDefault("chrome_dirs", []chrome.PathConfig{})
	config.SetDefault("chrome_profiles", []string{})
	if err := config.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("reading configuration: %w", err)
	}
	loaded := Config{viper: config, ConfigDir: configDir, DesktopOS: runtime.GOOS}
	if err := config.Unmarshal(&loaded); err != nil {
		return nil, fmt.Errorf("unmarshalling config to struct: %w", err)
	}
	if err := loaded.validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	if loaded.ChromeDirs == nil {
		loaded.ChromeDirs = []chrome.PathConfig{}
	}
	if loaded.ChromeProfiles == nil {
		loaded.ChromeProfiles = []string{}
	}
	if loaded.UpstreamProxies == nil {
		loaded.UpstreamProxies = []UpstreamProxyConfig{}
	}
	if loaded.GlobalScopeRules == nil {
		loaded.GlobalScopeRules = []GlobalScopeRuleConfig{}
	}
	if err := restrictConfigWithCredentials(config.ConfigFileUsed(), loaded.UpstreamProxies); err != nil {
		return nil, err
	}
	return &loaded, nil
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
