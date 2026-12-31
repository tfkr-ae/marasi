package localstore_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

const librarySettingsSchemaV1 = `[
	{"key":"header","label":"Header","type":"text","default":"Authorization"},
	{"key":"highlight","label":"Highlight","type":"number","default":3,"min":1,"max":8},
	{"key":"enabled","label":"Enabled","type":"boolean","default":true},
	{"key":"mode","label":"Mode","type":"choice","default":"fast","choices":["fast","slow"]}
]`

const librarySettingsSchemaV2 = `[
	{"key":"header","label":"Header","type":"text","default":"Cookie"},
	{"key":"highlight","label":"Highlight","type":"number","default":1,"min":1,"max":4},
	{"key":"mode","label":"Mode","type":"boolean","default":true},
	{"key":"added","label":"Added","type":"text","default":"new"}
]`

func buildSettingsPackageZip(t *testing.T, id, version, settingsJSON string) []byte {
	t.Helper()
	return buildPackageZip(t, map[string]string{
		"manifest.json": fmt.Sprintf(`{"id":%q,"name":"Tuned","version":%q,"permissions":["hooks:read"],"settings":%s}`, id, version, settingsJSON),
		"hooks.lua":     `return { request = function() end }`,
		"index.json":    `{"hooks":["request"],"routes":{}}`,
	})
}

func TestParseLibrarySettingsIfMatch(t *testing.T) {
	t.Parallel()

	const validToken = "01937d13-9632-75b1-9e73-c5129b06fa8c.4"
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"none", "none"},
		{`"none"`, "none"},
		{"  none  ", "none"},
		{validToken, validToken},
		{`"` + validToken + `"`, validToken},
	} {
		got, err := localstore.ParseLibrarySettingsIfMatch(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("ParseLibrarySettingsIfMatch(%q)\nwanted:\n%q, nil\ngot:\n%q, %v", tc.raw, tc.want, got, err)
		}
	}

	for _, bad := range []string{
		"",
		"   ",
		`""`,
		"*",
		`W/"` + validToken + `"`,
		"01937d13-9632-75b1-9e73-c5129b06fa8c.0",
		"01937d13-9632-75b1-9e73-c5129b06fa8c.-1",
		"01937d13-9632-75b1-9e73-c5129b06fa8c.abc",
		"not-a-uuid.1",
		"01937d13-9632-75b1-9e73-c5129b06fa8c",
		`"` + validToken,
	} {
		if got, err := localstore.ParseLibrarySettingsIfMatch(bad); err == nil {
			t.Errorf("ParseLibrarySettingsIfMatch(%q)\nwanted:\nerror\ngot:\n%q, nil", bad, got)
		}
	}
}

func TestLibrarySettingsLifecycle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := localstore.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("opening local store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	t.Run("should refuse missing packages", func(t *testing.T) {
		if _, err := store.GetLibrarySettings(ctx, "tfkr/missing"); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound\ngot:\n%v", err)
		}
		if _, _, err := store.SetLibrarySettings(ctx, "tfkr/missing", map[string]any{}, nil, 0); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound\ngot:\n%v", err)
		}
		if _, _, err := store.ResetLibrarySettings(ctx, "tfkr/missing", nil); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound\ngot:\n%v", err)
		}
		if _, _, err := store.ResetLibrarySettingKey(ctx, "tfkr/missing", "header", nil); !errors.Is(err, localstore.ErrNotFound) {
			t.Fatalf("\nwanted:\nErrNotFound\ngot:\n%v", err)
		}
		if overrides, err := store.GetLibrarySettingOverrides(ctx, "tfkr/missing"); err != nil || overrides != nil {
			t.Fatalf("\nwanted:\nnil overrides for missing package\ngot:\n%v, %v", overrides, err)
		}
	})

	t.Run("should store only overrides, enforce preconditions, and reset per key or all", func(t *testing.T) {
		zipV1 := buildSettingsPackageZip(t, "tfkr/tuned", "1.0.0", librarySettingsSchemaV1)
		if _, err := store.InstallLibraryPackage(ctx, zipV1); err != nil {
			t.Fatalf("installing v1: %v", err)
		}

		initial, err := store.GetLibrarySettings(ctx, "tfkr/tuned")
		if err != nil {
			t.Fatalf("getting initial settings: %v", err)
		}
		wantDefaults := map[string]any{"header": "Authorization", "highlight": 3.0, "enabled": true, "mode": "fast"}
		if !maps.Equal(initial.Settings, wantDefaults) || len(initial.Overrides) != 0 || initial.SettingsToken != localstore.NoLibrarySettingsToken || initial.UpdatedAt != nil {
			t.Fatalf("\nwanted:\ndefaults with empty overrides and token none\ngot:\n%+v", initial)
		}

		// Invalid value changes nothing.
		if _, _, err := store.SetLibrarySettings(ctx, "tfkr/tuned", map[string]any{"highlight": 99.0}, nil, 0); !errors.Is(err, domain.ErrInvalidExtensionSettings) {
			t.Fatalf("\nwanted:\nErrInvalidExtensionSettings\ngot:\n%v", err)
		}

		// Save two overrides with If-Match: "none".
		noneToken := localstore.NoLibrarySettingsToken
		saved1, changed, err := store.SetLibrarySettings(ctx, "tfkr/tuned", map[string]any{"header": "X-Global", "highlight": 7.0}, &noneToken, 0)
		if err != nil || !changed {
			t.Fatalf("saving overrides: %v (changed=%v)", err, changed)
		}
		if saved1.SettingsToken == localstore.NoLibrarySettingsToken || saved1.UpdatedAt == nil {
			t.Fatalf("\nwanted:\nnon-none token and updated_at\ngot:\n%+v", saved1)
		}
		wantOverrides := map[string]any{"header": "X-Global", "highlight": 7.0}
		wantEffective := map[string]any{"header": "X-Global", "highlight": 7.0, "enabled": true, "mode": "fast"}
		if !maps.Equal(saved1.Overrides, wantOverrides) || !maps.Equal(saved1.Settings, wantEffective) {
			t.Fatalf("\nwanted:\noverrides %v effective %v\ngot:\noverrides %v effective %v", wantOverrides, wantEffective, saved1.Overrides, saved1.Settings)
		}

		// Stale token ("none") must be rejected with ErrLibrarySettingsConflict.
		if _, _, err := store.SetLibrarySettings(ctx, "tfkr/tuned", map[string]any{"header": "X-Stale"}, &noneToken, 0); !errors.Is(err, localstore.ErrLibrarySettingsConflict) {
			t.Fatalf("\nwanted:\nErrLibrarySettingsConflict\ngot:\n%v", err)
		}

		// Reset an unset key is idempotent (changed=false, token unchanged).
		unchanged, changed, err := store.ResetLibrarySettingKey(ctx, "tfkr/tuned", "mode", &saved1.SettingsToken)
		if err != nil || changed || unchanged.SettingsToken != saved1.SettingsToken {
			t.Fatalf("\nwanted:\nidempotent reset for unset key\ngot:\n%+v changed=%v err=%v", unchanged, changed, err)
		}

		// Reset an undeclared key fails with ErrInvalidExtensionSettings.
		if _, _, err := store.ResetLibrarySettingKey(ctx, "tfkr/tuned", "unknown", &saved1.SettingsToken); !errors.Is(err, domain.ErrInvalidExtensionSettings) {
			t.Fatalf("\nwanted:\nErrInvalidExtensionSettings\ngot:\n%v", err)
		}

		// Reset one overridden key keeps the other and bumps revision.
		afterKeyReset, changed, err := store.ResetLibrarySettingKey(ctx, "tfkr/tuned", "highlight", &saved1.SettingsToken)
		if err != nil || !changed {
			t.Fatalf("resetting highlight: %v (changed=%v)", err, changed)
		}
		if !maps.Equal(afterKeyReset.Overrides, map[string]any{"header": "X-Global"}) || afterKeyReset.Settings["highlight"] != 3.0 || afterKeyReset.SettingsToken == saved1.SettingsToken {
			t.Fatalf("\nwanted:\nhighlight back to default with bumped token\ngot:\n%+v", afterKeyReset)
		}

		// Resetting the last overridden key clears the row and returns token "none".
		afterLastKey, changed, err := store.ResetLibrarySettingKey(ctx, "tfkr/tuned", "header", &afterKeyReset.SettingsToken)
		if err != nil || !changed || afterLastKey.SettingsToken != localstore.NoLibrarySettingsToken || len(afterLastKey.Overrides) != 0 || afterLastKey.UpdatedAt != nil {
			t.Fatalf("\nwanted:\nall cleared and token none\ngot:\n%+v changed=%v err=%v", afterLastKey, changed, err)
		}

		// Re-saving mints a new settings_id so saved1's old ".1" token never matches again.
		recreated, changed, err := store.SetLibrarySettings(ctx, "tfkr/tuned", map[string]any{"mode": "slow"}, &noneToken, 0)
		if err != nil || !changed || recreated.SettingsToken == saved1.SettingsToken {
			t.Fatalf("\nwanted:\nfresh settings token distinct from %q\ngot:\n%+v changed=%v err=%v", saved1.SettingsToken, recreated, changed, err)
		}
		if _, _, err := store.ResetLibrarySettings(ctx, "tfkr/tuned", &saved1.SettingsToken); !errors.Is(err, localstore.ErrLibrarySettingsConflict) {
			t.Fatalf("\nwanted:\nErrLibrarySettingsConflict for old token\ngot:\n%v", err)
		}

		// Reset all clears overrides; repeating is a no-op.
		cleared, changed, err := store.ResetLibrarySettings(ctx, "tfkr/tuned", &recreated.SettingsToken)
		if err != nil || !changed || cleared.SettingsToken != localstore.NoLibrarySettingsToken || len(cleared.Overrides) != 0 {
			t.Fatalf("\nwanted:\ncleared settings\ngot:\n%+v changed=%v err=%v", cleared, changed, err)
		}
		again, changed, err := store.ResetLibrarySettings(ctx, "tfkr/tuned", &noneToken)
		if err != nil || changed || again.SettingsToken != localstore.NoLibrarySettingsToken {
			t.Fatalf("\nwanted:\nno-op reset all\ngot:\n%+v changed=%v err=%v", again, changed, err)
		}
	})

	t.Run("should prune invalid or removed overrides on package update and delete all settings on package removal", func(t *testing.T) {
		zipV1 := buildSettingsPackageZip(t, "tfkr/pruned", "1.0.0", librarySettingsSchemaV1)
		if _, err := store.InstallLibraryPackage(ctx, zipV1); err != nil {
			t.Fatalf("installing v1: %v", err)
		}
		saved, _, err := store.SetLibrarySettings(ctx, "tfkr/pruned", map[string]any{
			"header":    "X-Keep",
			"highlight": 7.0,    // exceeds v2 max of 4 -> pruned
			"enabled":   false,  // removed in v2 -> pruned
			"mode":      "slow", // changes to boolean in v2 -> pruned
		}, nil, 0)
		if err != nil {
			t.Fatalf("setting v1 overrides: %v", err)
		}

		zipV2 := buildSettingsPackageZip(t, "tfkr/pruned", "2.0.0", librarySettingsSchemaV2)
		outcome, err := store.UpsertLibraryPackageWithOutcome(ctx, zipV2, 0)
		if err != nil {
			t.Fatalf("updating to v2: %v", err)
		}
		if !outcome.Replaced || !outcome.SettingsPruned {
			t.Fatalf("\nwanted:\nReplaced=true SettingsPruned=true\ngot:\n%+v", outcome)
		}
		wantOverrides := map[string]any{"header": "X-Keep"}
		wantEffective := map[string]any{"header": "X-Keep", "highlight": 1.0, "mode": true, "added": "new"}
		if !maps.Equal(outcome.Settings.Overrides, wantOverrides) || !maps.Equal(outcome.Settings.Settings, wantEffective) {
			t.Fatalf("\nwanted:\noverrides %v effective %v\ngot:\noverrides %v effective %v", wantOverrides, wantEffective, outcome.Settings.Overrides, outcome.Settings.Settings)
		}
		if outcome.Settings.SettingsToken == saved.SettingsToken {
			t.Fatalf("\nwanted:\nbumped settings token after pruning\ngot:\nunchanged %q", outcome.Settings.SettingsToken)
		}

		// Re-installing v1 later must NOT resurrect pruned keys.
		backToV1, err := store.UpsertLibraryPackageWithOutcome(ctx, zipV1, 0)
		if err != nil {
			t.Fatalf("re-installing v1: %v", err)
		}
		if backToV1.SettingsPruned {
			t.Fatalf("\nwanted:\nSettingsPruned=false when remaining overrides still fit\ngot:\ntrue")
		}
		gotV1, err := store.GetLibrarySettings(ctx, "tfkr/pruned")
		if err != nil {
			t.Fatalf("reading settings after re-installing v1: %v", err)
		}
		if !maps.Equal(gotV1.Overrides, map[string]any{"header": "X-Keep"}) {
			t.Fatalf("\nwanted:\nonly header kept (pruned keys stayed gone)\ngot:\n%v", gotV1.Overrides)
		}

		// Updating to a package with no settings prunes all remaining overrides and clears the row.
		zipNoSettings := buildSettingsPackageZip(t, "tfkr/pruned", "3.0.0", `[]`)
		clearedOutcome, err := store.UpsertLibraryPackageWithOutcome(ctx, zipNoSettings, 0)
		if err != nil {
			t.Fatalf("updating to v3: %v", err)
		}
		if !clearedOutcome.SettingsPruned || clearedOutcome.Settings.SettingsToken != localstore.NoLibrarySettingsToken || len(clearedOutcome.Settings.Overrides) != 0 {
			t.Fatalf("\nwanted:\nall overrides pruned and token none\ngot:\n%+v", clearedOutcome)
		}

		// Re-install v1, save global settings, delete library package -> global settings deleted too.
		if _, err := store.InstallLibraryPackage(ctx, zipV1); err != nil {
			t.Fatalf("re-installing v1: %v", err)
		}
		if _, _, err := store.SetLibrarySettings(ctx, "tfkr/pruned", map[string]any{"header": "X-Doomed"}, nil, 0); err != nil {
			t.Fatalf("saving overrides before delete: %v", err)
		}
		if err := store.DeleteLibraryPackage(ctx, "tfkr/pruned"); err != nil {
			t.Fatalf("deleting library package: %v", err)
		}
		if overrides, err := store.GetLibrarySettingOverrides(ctx, "tfkr/pruned"); err != nil || overrides != nil {
			t.Fatalf("\nwanted:\nno saved overrides after library delete\ngot:\n%v, %v", overrides, err)
		}
		// Re-adding starts clean with defaults.
		if _, err := store.InstallLibraryPackage(ctx, zipV1); err != nil {
			t.Fatalf("re-adding package: %v", err)
		}
		fresh, err := store.GetLibrarySettings(ctx, "tfkr/pruned")
		if err != nil {
			t.Fatalf("reading fresh settings: %v", err)
		}
		if len(fresh.Overrides) != 0 || fresh.SettingsToken != localstore.NoLibrarySettingsToken || fresh.Settings["header"] != "Authorization" {
			t.Fatalf("\nwanted:\nclean defaults after re-add\ngot:\n%+v", fresh)
		}
	})
}
