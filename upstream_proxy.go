package marasi

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

var (
	// ErrInvalidUpstreamProxy reports an upstream proxy name, URL or CA that
	// cannot be used. Its messages never contain the URL, which can hold
	// credentials.
	ErrInvalidUpstreamProxy = errors.New("invalid upstream proxy")
	// ErrUpstreamProxyExists reports an add of a name already in the list.
	ErrUpstreamProxyExists = errors.New("upstream proxy already exists")
	// ErrUpstreamProxyNotFound reports a name missing from the list.
	ErrUpstreamProxyNotFound = errors.New("upstream proxy not found")
)

// UpstreamProxyScheme is a scheme an upstream proxy URL can use.
type UpstreamProxyScheme string

const (
	UpstreamProxyHTTP   UpstreamProxyScheme = "http"
	UpstreamProxyHTTPS  UpstreamProxyScheme = "https"
	UpstreamProxySOCKS5 UpstreamProxyScheme = "socks5"
)

// UpstreamProxyConfig is one entry of the machine's upstream proxy list in
// marasi.db (docs/adr/2026-10-23-upstream-proxies-are-listed-per-machine-and-selected-per-project.md).
type UpstreamProxyConfig struct {
	// Name matches the client-name pattern.
	Name string `mapstructure:"name" yaml:"name"`
	// URL is scheme://[user[:pass]@]host:port.
	URL string `mapstructure:"url" yaml:"url"`
	// CA is an extra trusted CA certificate as PEM, copied in when added.
	// Empty means none.
	CA string `mapstructure:"ca" yaml:"ca,omitempty"`
}

// UpstreamProxyUpdate changes an entry. A nil field is left as it is, and
// an empty CA removes the CA.
type UpstreamProxyUpdate struct {
	URL *string
	CA  *string
}

// UpstreamProxyAddress is an entry's URL without its credentials.
type UpstreamProxyAddress struct {
	Scheme         UpstreamProxyScheme
	Host           string
	Port           int
	HasCredentials bool
}

// UpstreamProxySelectionKey is the client setting under domain.ReservedClient
// that holds a project's upstream proxy selection as a JSON string. A
// missing key means none.
const UpstreamProxySelectionKey = "upstream_proxy.active"

// LoadUpstreamProxySelection reads a project's selection, "" for none. A
// stored value that is not a JSON string is returned as it is, with an
// error wrapping ErrInvalidUpstreamProxy.
func LoadUpstreamProxySelection(repository domain.ConfigRepository) (string, error) {
	setting, err := repository.GetClientSetting(domain.ReservedClient, UpstreamProxySelectionKey)
	if errors.Is(err, domain.ErrClientSettingNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the upstream proxy selection: %w", err)
	}
	// A pointer tells JSON null, which decodes into a string as "", from "".
	var name *string
	if err := json.Unmarshal(setting.Value, &name); err != nil || name == nil {
		// No list entry can match a value that is not a name, so routing
		// by the raw value fails closed.
		return string(setting.Value), fmt.Errorf("%w: the selection is not a JSON string", ErrInvalidUpstreamProxy)
	}
	return *name, nil
}

// StoreUpstreamProxySelection writes a project's selection, deleting it for
// none ("").
func StoreUpstreamProxySelection(repository domain.ConfigRepository, name string) error {
	if name == "" {
		if err := repository.DeleteClientSetting(domain.ReservedClient, UpstreamProxySelectionKey); err != nil {
			return fmt.Errorf("clearing the upstream proxy selection: %w", err)
		}
		return nil
	}
	value, err := json.Marshal(name)
	if err != nil {
		return fmt.Errorf("encoding the upstream proxy selection: %w", err)
	}
	if _, err := repository.SetMarasiSetting(UpstreamProxySelectionKey, value); err != nil {
		return fmt.Errorf("storing the upstream proxy selection: %w", err)
	}
	return nil
}

// ValidateUpstreamProxyName checks name against the client-name pattern.
func ValidateUpstreamProxyName(name string) error {
	if domain.ValidateClientName(name) != nil {
		return fmt.Errorf("%w: name %q must match ^[a-z0-9][a-z0-9._-]{0,63}$", ErrInvalidUpstreamProxy, name)
	}
	return nil
}

// ParseUpstreamProxyURL parses an upstream proxy URL: scheme http, https or
// socks5, optional user:pass@, a host and a port, and nothing else. The
// returned URL keeps the credentials.
func ParseUpstreamProxyURL(raw string) (*url.URL, UpstreamProxyAddress, error) {
	// url.Parse errors quote the input, which can hold credentials.
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, UpstreamProxyAddress{}, fmt.Errorf("%w: the URL does not parse", ErrInvalidUpstreamProxy)
	}
	scheme := UpstreamProxyScheme(parsed.Scheme)
	switch scheme {
	case UpstreamProxyHTTP, UpstreamProxyHTTPS, UpstreamProxySOCKS5:
	default:
		return nil, UpstreamProxyAddress{}, fmt.Errorf("%w: the URL scheme must be http, https or socks5", ErrInvalidUpstreamProxy)
	}
	if parsed.Opaque != "" || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, UpstreamProxyAddress{}, fmt.Errorf("%w: the URL must have only a scheme, credentials, a host and a port", ErrInvalidUpstreamProxy)
	}
	if parsed.Hostname() == "" {
		return nil, UpstreamProxyAddress{}, fmt.Errorf("%w: the URL has no host", ErrInvalidUpstreamProxy)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port < 1 || port > 65535 {
		return nil, UpstreamProxyAddress{}, fmt.Errorf("%w: the URL needs a port from 1 to 65535", ErrInvalidUpstreamProxy)
	}
	return parsed, UpstreamProxyAddress{
		Scheme:         scheme,
		Host:           parsed.Hostname(),
		Port:           port,
		HasCredentials: parsed.User != nil,
	}, nil
}

// ParseUpstreamProxyCA parses a PEM bundle that must hold at least one
// certificate and returns them.
func ParseUpstreamProxyCA(data string) ([]*x509.Certificate, error) {
	var certificates []*x509.Certificate
	rest := []byte(data)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: the CA holds a certificate that does not parse", ErrInvalidUpstreamProxy)
		}
		certificates = append(certificates, certificate)
	}
	if len(certificates) == 0 {
		return nil, fmt.Errorf("%w: the CA must be PEM holding at least one certificate", ErrInvalidUpstreamProxy)
	}
	return certificates, nil
}

// ValidateUpstreamProxy checks every field of entry.
func ValidateUpstreamProxy(entry UpstreamProxyConfig) error {
	if err := ValidateUpstreamProxyName(entry.Name); err != nil {
		return err
	}
	if _, _, err := ParseUpstreamProxyURL(entry.URL); err != nil {
		return err
	}
	if entry.CA != "" {
		if _, err := ParseUpstreamProxyCA(entry.CA); err != nil {
			return err
		}
	}
	return nil
}

// AddUpstreamProxy appends entry to the upstream proxy list in marasi.db.
func (cfg *Config) AddUpstreamProxy(entry UpstreamProxyConfig) error {
	if err := ValidateUpstreamProxy(entry); err != nil {
		return err
	}
	var entries []localstore.UpstreamProxyRecord
	err := withConfigStore(context.Background(), cfg.ConfigDir, func(store *localstore.Store) error {
		var addErr error
		entries, addErr = store.AddUpstreamProxy(context.Background(), localstore.UpstreamProxyRecord{
			Name: entry.Name,
			URL:  entry.URL,
			CA:   entry.CA,
		})
		if errors.Is(addErr, localstore.ErrAlreadyExists) {
			return fmt.Errorf("%w: %s", ErrUpstreamProxyExists, entry.Name)
		}
		return addErr
	})
	if err != nil {
		return err
	}
	cfg.UpstreamProxies = upstreamProxiesFromRecords(entries)
	return nil
}

// UpdateUpstreamProxy changes the named entry in marasi.db.
func (cfg *Config) UpdateUpstreamProxy(name string, update UpstreamProxyUpdate) error {
	var entries []localstore.UpstreamProxyRecord
	err := withConfigStore(context.Background(), cfg.ConfigDir, func(store *localstore.Store) error {
		var updateErr error
		entries, updateErr = store.UpdateUpstreamProxy(context.Background(), name, func(existing localstore.UpstreamProxyRecord) (localstore.UpstreamProxyRecord, error) {
			next := UpstreamProxyConfig{Name: existing.Name, URL: existing.URL, CA: existing.CA}
			if update.URL != nil {
				next.URL = *update.URL
			}
			if update.CA != nil {
				next.CA = *update.CA
			}
			if err := ValidateUpstreamProxy(next); err != nil {
				return localstore.UpstreamProxyRecord{}, err
			}
			return localstore.UpstreamProxyRecord{Name: next.Name, URL: next.URL, CA: next.CA}, nil
		})
		if errors.Is(updateErr, localstore.ErrNotFound) {
			return fmt.Errorf("%w: %s", ErrUpstreamProxyNotFound, name)
		}
		return updateErr
	})
	if err != nil {
		return err
	}
	cfg.UpstreamProxies = upstreamProxiesFromRecords(entries)
	return nil
}

// RemoveUpstreamProxy removes the named entry from marasi.db.
func (cfg *Config) RemoveUpstreamProxy(name string) error {
	var entries []localstore.UpstreamProxyRecord
	err := withConfigStore(context.Background(), cfg.ConfigDir, func(store *localstore.Store) error {
		var delErr error
		entries, delErr = store.DeleteUpstreamProxy(context.Background(), name)
		if errors.Is(delErr, localstore.ErrNotFound) {
			return fmt.Errorf("%w: %s", ErrUpstreamProxyNotFound, name)
		}
		return delErr
	})
	if err != nil {
		return err
	}
	cfg.UpstreamProxies = upstreamProxiesFromRecords(entries)
	return nil
}

// UpstreamProxyIndex returns the index of the entry called name in
// entries, or -1 when there is none.
func UpstreamProxyIndex(entries []UpstreamProxyConfig, name string) int {
	return slices.IndexFunc(entries, func(entry UpstreamProxyConfig) bool {
		return entry.Name == name
	})
}

func upstreamProxiesFromRecords(records []localstore.UpstreamProxyRecord) []UpstreamProxyConfig {
	proxies := make([]UpstreamProxyConfig, len(records))
	for i, record := range records {
		proxies[i] = UpstreamProxyConfig{Name: record.Name, URL: record.URL, CA: record.CA}
	}
	return proxies
}
