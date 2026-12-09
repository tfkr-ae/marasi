package marasi

import (
	"slices"

	"github.com/tfkr-ae/marasi/domain"
)

// builtinScopeRules are the built-in global scope rules: the Chrome
// background-noise excludes the Compass script used to seed. Each id is
// fixed, so every machine's copy of a built-in is the same rule in a shared
// project. A release adds a built-in by appending it with a new id; an id is
// never reused.
var builtinScopeRules = []GlobalScopeRuleConfig{
	{ID: "6e6381c3-95f4-4517-9f54-e1dda5d05b22", Action: domain.ScopeExclude, Host: `.*\.gstatic\.com`, Enabled: true, Note: "Chrome background noise: Google static content"},
	{ID: "0cd9b0a2-6ec0-47ec-a154-24fb937fb090", Action: domain.ScopeExclude, Host: `.*\.googleapis\.com`, Enabled: true, Note: "Chrome background noise: Google APIs, including the component updater"},
	{ID: "e841b612-d945-4e35-8103-8bd7dea4ae1c", Action: domain.ScopeExclude, Path: `.*/complete/search.*`, Enabled: true, Note: "Chrome background noise: omnibox suggestions"},
	{ID: "ee195afb-1fd6-49b1-a3f9-d530871d7b25", Action: domain.ScopeExclude, Path: `.*GetAsyncData.*`, Enabled: true, Note: "Chrome background noise: GetAsyncData"},
	{ID: "f2c913eb-2730-4fe8-ba65-d98801e5c018", Action: domain.ScopeExclude, Path: `.*/optimizationguide.*`, Enabled: true, Note: "Chrome background noise: optimization guide"},
	{ID: "7f354e9d-aa4c-4178-ac03-528856439ba4", Action: domain.ScopeExclude, Host: `encrypted-tbn[0-9]+\.gstatic\.com`, Enabled: true, Note: "Chrome background noise: Google image thumbnails (tbn:ANd9Gc)"},
	{ID: "a39fe56e-61f9-450d-9391-333e81ff459d", Action: domain.ScopeExclude, Host: `android\.clients\.google\.com`, Enabled: true, Note: "Chrome background noise: GCM registration"},
	{ID: "8026a866-37d2-4ac7-9ccd-bef25b572c85", Action: domain.ScopeExclude, Host: `accounts\.google\.com`, Path: `/ListAccounts`, Enabled: true, Note: "Chrome background noise: signed-in account check"},
	{ID: "090a2064-0671-4fa5-a0bb-7f6a20c57623", Action: domain.ScopeExclude, Host: `.*\.gvt1\.com`, Enabled: true, Note: "Chrome background noise: component updater downloads"},
}

// BuiltinScopeRules returns the built-in global scope rules as shipped.
func BuiltinScopeRules() []GlobalScopeRuleConfig {
	return slices.Clone(builtinScopeRules)
}

// IsBuiltinScopeRule reports whether id is the id of a shipped built-in.
func IsBuiltinScopeRule(id string) bool {
	return slices.ContainsFunc(builtinScopeRules, func(builtin GlobalScopeRuleConfig) bool { return builtin.ID == id })
}

// GiveBuiltinScopeRules adds to rules each shipped built-in whose id is not
// in given, the ids of the built-ins this config has ever been given, and
// records it. A built-in the tester deleted stays in given and is not added
// again; one already among rules is only recorded. It reports whether
// anything changed.
func GiveBuiltinScopeRules(rules []GlobalScopeRuleConfig, given []string) ([]GlobalScopeRuleConfig, []string, bool) {
	changed := false
	for _, builtin := range builtinScopeRules {
		if slices.Contains(given, builtin.ID) {
			continue
		}
		if !changed {
			rules, given, changed = slices.Clone(rules), slices.Clone(given), true
		}
		if GlobalScopeRuleIndex(rules, builtin.ID) < 0 {
			rules = append(rules, builtin)
		}
		given = append(given, builtin.ID)
	}
	return rules, given, changed
}

// ResetBuiltinScopeRules restores each shipped built-in among rules to its
// shipped state in place, adds back the ones missing, and records them all
// as given. The tester's own globals are kept as they are.
func ResetBuiltinScopeRules(rules []GlobalScopeRuleConfig, given []string) ([]GlobalScopeRuleConfig, []string) {
	rules, given = slices.Clone(rules), slices.Clone(given)
	for _, builtin := range builtinScopeRules {
		if i := GlobalScopeRuleIndex(rules, builtin.ID); i >= 0 {
			rules[i] = builtin
		} else {
			rules = append(rules, builtin)
		}
		if !slices.Contains(given, builtin.ID) {
			given = append(given, builtin.ID)
		}
	}
	return rules, given
}

// SaveBuiltinScopeRules writes rules as global_scope_rules and given as
// given_builtin_scope_rules in one write. Callers hold the config lock and
// reread first (docs/adr/2026-10-06-chrome-config-lock-reread.md).
func (cfg *Config) SaveBuiltinScopeRules(rules []GlobalScopeRuleConfig, given []string) error {
	previousRules, previousGiven := cfg.viper.Get("global_scope_rules"), cfg.viper.Get("given_builtin_scope_rules")
	cfg.viper.Set("global_scope_rules", rules)
	cfg.viper.Set("given_builtin_scope_rules", given)
	if err := cfg.writeConfig(); err != nil {
		cfg.viper.Set("global_scope_rules", previousRules)
		cfg.viper.Set("given_builtin_scope_rules", previousGiven)
		return err
	}
	cfg.GlobalScopeRules, cfg.GivenBuiltinScopeRules = rules, given
	return nil
}
