package marasi

import (
	"context"
	"slices"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

// GlobalScopeRuleConfig is one global scope rule (GLOSSARY) stored in
// marasi.db. ID is a UUID, and the other fields are a project rule's.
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

// SaveGlobalScopeRules writes rules to marasi.db.
func (cfg *Config) SaveGlobalScopeRules(rules []GlobalScopeRuleConfig) error {
	records := GlobalScopeRulesToRecords(rules)
	err := withConfigStore(context.Background(), cfg.ConfigDir, func(store *localstore.Store) error {
		return store.MutateGlobalScopeRules(context.Background(), func(_ []localstore.GlobalScopeRuleRecord, _ []string) ([]localstore.GlobalScopeRuleRecord, []string, bool, error) {
			return records, nil, true, nil
		})
	})
	if err != nil {
		return err
	}
	cfg.GlobalScopeRules = slices.Clone(rules)
	return nil
}

// GlobalScopeRulesToRecords converts config rules into localstore records.
func GlobalScopeRulesToRecords(rules []GlobalScopeRuleConfig) []localstore.GlobalScopeRuleRecord {
	records := make([]localstore.GlobalScopeRuleRecord, len(rules))
	for i, rule := range rules {
		records[i] = localstore.GlobalScopeRuleRecord{
			ID:      rule.ID,
			Action:  rule.Action,
			Scheme:  rule.Scheme,
			Host:    rule.Host,
			Port:    rule.Port,
			Path:    rule.Path,
			Enabled: rule.Enabled,
			Note:    rule.Note,
		}
	}
	return records
}

func globalScopeRulesFromRecords(records []localstore.GlobalScopeRuleRecord) []GlobalScopeRuleConfig {
	rules := make([]GlobalScopeRuleConfig, len(records))
	for i, rec := range records {
		rules[i] = GlobalScopeRuleConfig{
			ID:      rec.ID,
			Action:  rec.Action,
			Scheme:  rec.Scheme,
			Host:    rec.Host,
			Port:    rec.Port,
			Path:    rec.Path,
			Enabled: rec.Enabled,
			Note:    rec.Note,
		}
	}
	return rules
}

// GlobalScopeRulesFromRecords converts localstore records into config rules.
func GlobalScopeRulesFromRecords(records []localstore.GlobalScopeRuleRecord) []GlobalScopeRuleConfig {
	return globalScopeRulesFromRecords(records)
}
