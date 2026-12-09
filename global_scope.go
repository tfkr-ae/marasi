package marasi

import (
	"slices"

	"github.com/tfkr-ae/marasi/domain"
)

// GlobalScopeRuleConfig is one entry of the global_scope_rules section of
// marasi_config.yaml: a global scope rule (GLOSSARY). ID is a UUID, and the
// other fields are a project rule's.
type GlobalScopeRuleConfig struct {
	ID      string             `mapstructure:"id" yaml:"id"`
	Action  domain.ScopeAction `mapstructure:"action" yaml:"action"`
	Scheme  string             `mapstructure:"scheme" yaml:"scheme,omitempty"`
	Host    string             `mapstructure:"host" yaml:"host,omitempty"`
	Port    string             `mapstructure:"port" yaml:"port,omitempty"`
	Path    string             `mapstructure:"path" yaml:"path,omitempty"`
	Enabled bool               `mapstructure:"enabled" yaml:"enabled"`
	Note    string             `mapstructure:"note" yaml:"note,omitempty"`
}

// Rule is the global as a scope rule owned by itself, with no project id.
func (g GlobalScopeRuleConfig) Rule() domain.ScopeRule {
	return domain.ScopeRule{
		Action: g.Action, Scheme: g.Scheme, Host: g.Host, Port: g.Port, Path: g.Path,
		Enabled: g.Enabled, Note: g.Note, Owner: domain.ScopeOwnedByGlobal, OwnerID: g.ID,
	}
}

// GlobalScopeRuleFromRule is the config entry of rule, a global whose
// OwnerID is its id.
func GlobalScopeRuleFromRule(rule domain.ScopeRule) GlobalScopeRuleConfig {
	return GlobalScopeRuleConfig{
		ID: rule.OwnerID, Action: rule.Action, Scheme: rule.Scheme, Host: rule.Host, Port: rule.Port, Path: rule.Path,
		Enabled: rule.Enabled, Note: rule.Note,
	}
}

// GlobalScopeRuleIndex returns the index of the global of id in rules, or
// -1 when there is none.
func GlobalScopeRuleIndex(rules []GlobalScopeRuleConfig, id string) int {
	return slices.IndexFunc(rules, func(rule GlobalScopeRuleConfig) bool { return rule.ID == id })
}

// SaveGlobalScopeRules writes rules as global_scope_rules. Callers check the
// rules, hold the config lock and reread first
// (docs/adr/2026-10-06-chrome-config-lock-reread.md).
func (cfg *Config) SaveGlobalScopeRules(rules []GlobalScopeRuleConfig) error {
	previous := cfg.viper.Get("global_scope_rules")
	cfg.viper.Set("global_scope_rules", rules)
	if err := cfg.writeConfig(); err != nil {
		cfg.viper.Set("global_scope_rules", previous)
		return err
	}
	cfg.GlobalScopeRules = rules
	return nil
}
