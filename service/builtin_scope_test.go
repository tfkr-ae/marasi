package service

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tfkr-ae/marasi"
)

// The built-ins the tests name, by their fixed ids.
const (
	builtinGCM          = "a39fe56e-61f9-450d-9391-333e81ff459d"
	builtinListAccounts = "8026a866-37d2-4ac7-9ccd-bef25b572c85"
)

// builtinIDs are the ids of the shipped built-ins.
func builtinIDs() []string {
	var ids []string
	for _, builtin := range marasi.BuiltinScopeRules() {
		ids = append(ids, builtin.ID)
	}
	return ids
}

// globalIDs are the ids of globals.
func globalIDs(globals []listedGlobal) []string {
	ids := make([]string, len(globals))
	for i, global := range globals {
		ids[i] = global.ID
	}
	return ids
}

// builtinConfigDirs are the config dirs whose instances get the built-ins
// as a real machine does.
var builtinConfigDirs sync.Map

// builtinConfigDir is a fresh config dir whose instances get the built-ins.
func builtinConfigDir(t *testing.T) string {
	t.Helper()
	configDir := t.TempDir()
	builtinConfigDirs.Store(configDir, true)
	return configDir
}

// skipBuiltinScopeRules marks every built-in as given in a new config dir,
// so tests of other behaviour start with no globals. A dir from
// builtinConfigDir or with a config already written is left alone.
func skipBuiltinScopeRules(t *testing.T, configDir string) {
	t.Helper()
	if _, ok := builtinConfigDirs.Load(configDir); ok {
		return
	}
	if _, err := os.Stat(filepath.Join(configDir, "marasi.db")); err == nil {
		return
	}
	path := filepath.Join(configDir, "marasi_config.yaml")
	if _, err := os.Stat(path); err == nil {
		return
	}
	if err := os.WriteFile(path, []byte("given_builtin_scope_rules: ["+strings.Join(builtinIDs(), ", ")+"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeConfig writes marasi_config.yaml in a new config dir, as a config
// from before the built-ins would have it.
func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	configDir := builtinConfigDir(t)
	if err := os.WriteFile(filepath.Join(configDir, "marasi_config.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return configDir
}

// chromeNoise are requests Chrome sends on its own: GCM registration, the
// signed-in account check and the component updater.
var chromeNoise = []string{
	"https://android.clients.google.com/c2dm/register3",
	"https://accounts.google.com/ListAccounts?gpsia=1&source=ChromiumBrowser",
	"https://update.googleapis.com/service/update2/json",
	"http://redirector.gvt1.com/edgedl/release2/chrome_component/abc/1_all_crl-set.crx3",
	"https://www.gstatic.com/chrome/intelligence/assist/ranker/models/translate/2017/03/translate_ranker_model_20170329.pb.bin",
	"https://www.google.com/complete/search?client=chrome-omni&q=x",
}

func TestBuiltinScopeRules(t *testing.T) {
	t.Parallel()

	t.Run("should put Chrome's background requests out of scope in a new project on a fresh config", func(t *testing.T) {
		service := newUpstreamProxyServiceIn(t, builtinConfigDir(t))
		for _, rawURL := range chromeNoise {
			if got := service.scopeCheck(t, rawURL); got.InScope || got.Rule == nil {
				t.Errorf("\nwanted:\n%s out of scope by a rule\ngot:\n%+v", rawURL, got)
			}
		}
		for _, rawURL := range []string{"https://www.google.com/", "https://target.test/api", "https://accounts.google.com/signin"} {
			if got := service.scopeCheck(t, rawURL); !got.InScope {
				t.Errorf("\nwanted:\n%s in scope\ngot:\n%+v", rawURL, got)
			}
		}
	})
	t.Run("should give a fresh config every built-in once, and a second instance on it no more", func(t *testing.T) {
		configDir := builtinConfigDir(t)
		first := newUpstreamProxyServiceIn(t, configDir)
		want := builtinIDs()
		if got := globalIDs(first.globals(t)); !slices.Equal(got, want) {
			t.Fatalf("\nwanted:\nthe built-ins %v\ngot:\n%v", want, got)
		}
		gcm := first.globals(t)[slices.Index(want, builtinGCM)]
		if gcm.Action != "exclude" || gcm.Host != `android\.clients\.google\.com` || gcm.Path != "" || !gcm.Enabled || gcm.Note == "" {
			t.Fatalf("\nwanted:\nthe GCM built-in as shipped\ngot:\n%+v", gcm)
		}
		second := newUpstreamProxyServiceIn(t, configDir)
		second.reopen(t)
		if got := globalIDs(second.globals(t)); !slices.Equal(got, want) {
			t.Fatalf("\nwanted:\nstill only the built-ins %v\ngot:\n%v", want, got)
		}
		for _, id := range want {
			if copied, ok := second.copyOf(t, id); !ok || !copied.Enabled || copied.Orphaned == nil || *copied.Orphaned {
				t.Fatalf("\nwanted:\nan enabled copy of %s\ngot:\n%+v", id, second.copies(t))
			}
		}
	})

	t.Run("should give a config from before the built-ins every built-in and keep its own globals", func(t *testing.T) {
		const own = "11111111-2222-4333-8444-555555555555"
		configDir := writeConfig(t, "global_scope_rules:\n  - id: "+own+"\n    action: exclude\n    host: mine\\.test\n    enabled: true\n")
		service := newUpstreamProxyServiceIn(t, configDir)
		want := append([]string{own}, builtinIDs()...)
		if got := globalIDs(service.globals(t)); !slices.Equal(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
		for _, rawURL := range chromeNoise {
			if got := service.scopeCheck(t, rawURL); got.InScope {
				t.Errorf("\nwanted:\n%s out of scope\ngot:\n%+v", rawURL, got)
			}
		}
	})

	t.Run("should add a built-in the config was never given, and not one the tester deleted", func(t *testing.T) {
		configDir := builtinConfigDir(t)
		first := newUpstreamProxyServiceIn(t, configDir)
		first.mustCall(t, http.MethodDelete, "/scope/globals/"+builtinGCM, "")
		if _, ok := first.copyOf(t, builtinGCM); ok {
			t.Fatalf("\nwanted:\nthe deleted built-in's copy gone\ngot:\n%+v", first.copies(t))
		}
		first.reopen(t)
		if got := globalIDs(first.globals(t)); slices.Contains(got, builtinGCM) {
			t.Fatalf("\nwanted:\nthe deleted built-in not added back\ngot:\n%v", got)
		}
		if _, ok := first.copyOf(t, builtinGCM); ok {
			t.Fatalf("\nwanted:\nno copy of the deleted built-in after reopening\ngot:\n%+v", first.copies(t))
		}

		// A config given every built-in but one, as one from the release
		// before that built-in shipped would be.
		var given []string
		for _, id := range builtinIDs() {
			if id != builtinListAccounts {
				given = append(given, id)
			}
		}
		upgraded := writeConfig(t, "given_builtin_scope_rules: ["+strings.Join(given, ", ")+"]\n")
		second := newUpstreamProxyServiceIn(t, upgraded)
		if got := globalIDs(second.globals(t)); !slices.Equal(got, []string{builtinListAccounts}) {
			t.Fatalf("\nwanted:\nonly the new built-in %s\ngot:\n%v", builtinListAccounts, got)
		}
		if got := second.scopeCheck(t, chromeNoise[1]); got.InScope {
			t.Fatalf("\nwanted:\nListAccounts out of scope\ngot:\n%+v", got)
		}
	})

	t.Run("should reset the built-ins to their shipped state and leave the tester's own globals alone", func(t *testing.T) {
		service := newUpstreamProxyServiceIn(t, builtinConfigDir(t))
		own := service.addGlobal(t, `{"action":"exclude","host":"mine\\.test"}`)
		service.mustCall(t, http.MethodDelete, "/scope/globals/"+builtinGCM, "")
		service.mustCall(t, http.MethodPost, "/scope/globals/"+builtinListAccounts, `{"host":"changed\\.test","enabled":false}`)
		listAccounts, _ := service.copyOf(t, builtinListAccounts)
		service.mustCall(t, http.MethodPost, "/scope/rules/"+strconv.FormatInt(listAccounts.ID, 10), `{"enabled":false}`)

		reset := decodeJSON[struct {
			Items []listedGlobal `json:"items"`
		}](t, service.mustCall(t, http.MethodPost, "/scope/globals/reset", "")).Items
		if got := service.globals(t); !slices.Equal(got, reset) {
			t.Fatalf("\nwanted:\nreset to answer the globals %+v\ngot:\n%+v", got, reset)
		}
		if i := slices.IndexFunc(reset, func(g listedGlobal) bool { return g.ID == own.ID }); i < 0 || reset[i] != own {
			t.Fatalf("\nwanted:\nthe tester's own global kept as %+v\ngot:\n%+v", own, reset)
		}
		shipped := marasi.BuiltinScopeRules()
		for _, builtin := range shipped {
			i := slices.IndexFunc(reset, func(g listedGlobal) bool { return g.ID == builtin.ID })
			if i < 0 || reset[i].Host != builtin.Host || reset[i].Path != builtin.Path || reset[i].Action != string(builtin.Action) || reset[i].Enabled != builtin.Enabled || reset[i].Note != builtin.Note {
				t.Fatalf("\nwanted:\n%+v as shipped\ngot:\n%+v", builtin, reset)
			}
		}
		if len(reset) != len(shipped)+1 {
			t.Fatalf("\nwanted:\n%d globals\ngot:\n%+v", len(shipped)+1, reset)
		}
		// The open project gets the change through the merge, which keeps
		// its enabled flag.
		if got, ok := service.copyOf(t, builtinGCM); !ok || !got.Enabled {
			t.Fatalf("\nwanted:\nthe GCM built-in's copy back, enabled\ngot:\n%+v", service.copies(t))
		}
		if got, _ := service.copyOf(t, builtinListAccounts); got.ID != listAccounts.ID || got.Host != `accounts\.google\.com` || got.Enabled {
			t.Fatalf("\nwanted:\nthe same ListAccounts copy restored and still disabled\ngot:\n%+v", got)
		}
	})

	t.Run("should publish scope.updated when a reset ends a copy's orphaned status without changing it", func(t *testing.T) {
		configDir := builtinConfigDir(t)
		service := newUpstreamProxyServiceIn(t, configDir)
		other := newUpstreamProxyServiceIn(t, configDir)
		other.mustCall(t, http.MethodDelete, "/scope/globals/"+builtinGCM, "")
		// This instance's own change rereads the config, so it sees the GCM
		// built-in gone.
		service.addGlobal(t, `{"action":"exclude","host":"noise\\.test"}`)
		if copied, _ := service.copyOf(t, builtinGCM); copied.Orphaned == nil || !*copied.Orphaned {
			t.Fatalf("\nwanted:\nthe GCM copy orphaned\ngot:\n%+v", copied)
		}
		subscriber := service.server.events.subscribe()
		t.Cleanup(func() { service.server.events.unsubscribe(subscriber) })

		service.mustCall(t, http.MethodPost, "/scope/globals/reset", "")

		if got := nextNamedEvent(t, subscriber, "scope.updated"); !strings.Contains(got, `"owner_id":"`+builtinGCM+`","orphaned":false`) {
			t.Fatalf("\nwanted:\nscope.updated with the GCM copy no longer orphaned\ngot:\n%s", got)
		}
	})

	t.Run("should flag a shipped built-in and not a tester's global, in both lists and every response", func(t *testing.T) {
		service := newUpstreamProxyServiceIn(t, builtinConfigDir(t))
		own := service.addGlobal(t, `{"action":"exclude","host":"noise\\.test"}`)
		if own.Builtin {
			t.Fatalf("\nwanted:\nthe added global not built-in\ngot:\n%+v", own)
		}
		for _, global := range service.globals(t) {
			if want := global.ID != own.ID; global.Builtin != want {
				t.Fatalf("\nwanted:\nbuiltin %t on %s\ngot:\n%+v", want, global.ID, global)
			}
		}
		updated := decodeJSON[listedGlobal](t, service.mustCall(t, http.MethodPost, "/scope/globals/"+builtinGCM, `{"note":"mine"}`))
		if !updated.Builtin {
			t.Fatalf("\nwanted:\nthe updated GCM built-in flagged\ngot:\n%+v", updated)
		}
		reset := decodeJSON[struct {
			Items []listedGlobal `json:"items"`
		}](t, service.mustCall(t, http.MethodPost, "/scope/globals/reset", "")).Items
		if i := slices.IndexFunc(reset, func(g listedGlobal) bool { return g.ID == builtinGCM }); i < 0 || !reset[i].Builtin {
			t.Fatalf("\nwanted:\nthe reset list to flag the GCM built-in\ngot:\n%+v", reset)
		}

		project := service.addRule(t, `{"action":"exclude","host":"project\\.test"}`)
		for _, rule := range service.copies(t) {
			switch {
			case rule.ID == project.ID:
				if rule.Builtin != nil && *rule.Builtin {
					t.Fatalf("\nwanted:\na project rule not built-in\ngot:\n%+v", rule)
				}
			case rule.Builtin == nil || *rule.Builtin != (rule.OwnerID != own.ID):
				t.Fatalf("\nwanted:\nbuiltin %t on the copy of %s\ngot:\n%+v", rule.OwnerID != own.ID, rule.OwnerID, rule)
			}
		}
		gcm, _ := service.copyOf(t, builtinGCM)
		single := decodeJSON[listedCopyRule](t, service.mustCall(t, http.MethodPost, "/scope/rules/"+strconv.FormatInt(gcm.ID, 10), `{"enabled":false}`))
		if single.Builtin == nil || !*single.Builtin {
			t.Fatalf("\nwanted:\nthe single-rule response to flag the built-in's copy\ngot:\n%+v", single)
		}
		removed := decodeJSON[listedGlobal](t, service.mustCall(t, http.MethodDelete, "/scope/globals/"+own.ID, ""))
		if removed.Builtin {
			t.Fatalf("\nwanted:\nthe removed tester's global not built-in\ngot:\n%+v", removed)
		}
	})

	t.Run("should keep one copy of a built-in in a project two testers share", func(t *testing.T) {
		mine := newUpstreamProxyServiceIn(t, builtinConfigDir(t))
		theirs := newUpstreamProxyServiceIn(t, builtinConfigDir(t))
		mine.openProject(t, canonicalProjectPath(t, filepath.Join(t.TempDir(), "elsewhere.marasi")))
		theirs.openProject(t, mine.project)

		rules := theirs.copies(t)
		for _, id := range builtinIDs() {
			count := 0
			for _, rule := range rules {
				if rule.OwnerID == id {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("\nwanted:\none copy of %s\ngot:\n%+v", id, rules)
			}
		}
		if copied, _ := theirs.copyOf(t, builtinGCM); copied.Orphaned == nil || *copied.Orphaned {
			t.Fatalf("\nwanted:\nthe shared built-in's copy not orphaned for the second tester\ngot:\n%+v", copied)
		}
	})
}
