package marasi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/armory"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
	"github.com/tfkr-ae/marasi/wordlist"
)

type unusedArmoryRepository struct{ domain.ArmoryRepository }

// newArmoryScopeProxy is a proxy with an Armory over the wordlists hosts.txt,
// paths.txt and many.txt, and the given scope rules.
func newArmoryScopeProxy(t *testing.T, rules ...domain.ScopeRule) *Proxy {
	t.Helper()
	dir := t.TempDir()
	wordlists, err := wordlist.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	many := strings.Builder{}
	for i := range armoryScopeRequestLimit + 1 {
		fmt.Fprintf(&many, "%d\n", i)
	}
	for name, content := range map[string]string{
		"hosts.txt": "in.test\nother.test\nOTHER.test\nin.test:8443\n", "paths.txt": "a\nadmin\nb c\nadmin/x\n", "many.txt": many.String(),
	} {
		if err := os.WriteFile(filepath.Join(dir, "wordlists", name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manager, err := armory.NewManager(unusedArmoryRepository{}, wordlists, func(context.Context, string, uuid.UUID, bool) error {
		t.Error("\nwanted:\nnothing sent\ngot:\na request")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	store := scope.NewMemory()
	for _, rule := range rules {
		rule.Enabled, rule.Owner = true, domain.ScopeOwnedByProject
		if _, err := store.CreateRule(rule); err != nil {
			t.Fatal(err)
		}
	}
	return &Proxy{Armory: manager, Scope: store}
}

func TestProxy_CheckArmoryRunScope(t *testing.T) {
	t.Parallel()
	onlyInTest := []domain.ScopeRule{
		{Action: domain.ScopeInclude, Scheme: "https", Host: `in\.test`, Port: "443"},
		{Action: domain.ScopeExclude, Path: "/admin.*"},
	}
	run := func(raw string, attack domain.ArmoryAttackType, wordlists ...string) *domain.ArmoryRun {
		return &domain.ArmoryRun{TemplateSnapshot: raw, UseHTTPS: true, AttackType: attack, Wordlists: wordlists}
	}
	// flat is a check with each example as "url rule-id".
	type flat struct {
		enabled      bool
		gap          ArmoryScopeGap
		checked, out int
		examples     string
	}
	check := func(t *testing.T, proxy *Proxy, run *domain.ArmoryRun) flat {
		t.Helper()
		got, err := proxy.CheckArmoryRunScope(context.Background(), run)
		if err != nil {
			t.Fatal(err)
		}
		var examples []string
		for _, example := range got.Examples {
			id := int64(0)
			if example.Rule != nil {
				id = example.Rule.ID
			}
			examples = append(examples, fmt.Sprintf("%s %d", example.URL, id))
		}
		return flat{got.ScopeEnabled, got.Gap, got.CheckedURLs, got.OutOfScopeURLs, strings.Join(examples, ", ")}
	}
	query := "GET /login?q=@@x@@ HTTP/1.1\r\nHost: in.test\r\n\r\n"
	plain := run(query, domain.ArmoryAttackHarpoon, "many.txt")
	plain.UseHTTPS = false
	for _, test := range []struct {
		name string
		run  *domain.ArmoryRun
		want flat
	}{
		{"one URL when payloads only change the query", run(query, domain.ArmoryAttackHarpoon, "many.txt"), flat{true, "", 1, 0, ""}},
		{"the scheme and port the run uses", plain, flat{true, "", 1, 1, "http://in.test/login 0"}},
		{"each host a payload gives, once", run("GET / HTTP/1.1\r\nHost: @@in.test@@\r\n\r\n", domain.ArmoryAttackHarpoon, "hosts.txt"), flat{true, "", 3, 2, "https://other.test/ 0, https://in.test:8443/ 0"}},
		{"each path a payload gives, less one that is never sent", run("GET /@@x@@?q=1 HTTP/1.1\r\nHost: in.test\r\n\r\n", domain.ArmoryAttackHarpoon, "paths.txt"), flat{true, "", 3, 2, "https://in.test/admin 2, https://in.test/admin/x 2"}},
		{"the HTTP/2 authority", run("GET / HTTP/2\r\n:authority: @@in.test@@\r\n\r\n", domain.ArmoryAttackBroadside, "hosts.txt"), flat{true, "", 3, 2, "https://other.test/ 0, https://in.test:8443/ 0"}},
		{"the fallback URL when another position is attacked", run("GET /@@admin@@ HTTP/1.1\r\nHost: in.test\r\nX: @@y@@\r\n\r\n", domain.ArmoryAttackHarpoon, "missing.txt"), flat{true, ArmoryScopeWordlistError, 1, 1, "https://in.test/admin 2"}},
		{"each URL-affecting position's own wordlist in per-position harpoon", run("GET /@@a@@ HTTP/1.1\r\nHost: @@in.test@@\r\n\r\n", domain.ArmoryAttackHarpoon, "paths.txt", "hosts.txt"), flat{true, "", 5, 4, "https://in.test/admin 2, https://in.test/admin/x 2, https://other.test/a 0, https://in.test:8443/a 0"}},
		{"the fallback URL and each URL position in per-position harpoon without reading non-URL wordlists", run("GET /@@admin@@?q=@@y@@ HTTP/1.1\r\nHost: @@in.test@@\r\n\r\n", domain.ArmoryAttackHarpoon, "paths.txt", "missing.txt", "hosts.txt"), flat{true, "", 5, 4, "https://in.test/admin 2, https://in.test/admin/x 2, https://other.test/admin 2, https://in.test:8443/admin 2"}},
		{"a partial answer at the request limit", run("GET /@@x@@ HTTP/1.1\r\nHost: in.test\r\n\r\n", domain.ArmoryAttackMaelstrom, "many.txt"), flat{gap: ArmoryScopeRequestLimit}},
		{"a partial answer when no request can be read", run("GET @@x@@/ HTTP/1.1\r\nHost: in.test\r\n\r\n", domain.ArmoryAttackHarpoon, "paths.txt"), flat{true, ArmoryScopeTemplateError, 0, 0, ""}},
	} {
		t.Run("should check "+test.name, func(t *testing.T) {
			proxy := newArmoryScopeProxy(t, onlyInTest...)
			if err := proxy.Scope.SetDefault(domain.ScopeOut); err != nil {
				t.Fatal(err)
			}
			got := check(t, proxy, test.run)
			if test.want.gap == ArmoryScopeRequestLimit {
				// A slow machine runs out of time first.
				if got.gap != ArmoryScopeRequestLimit && got.gap != ArmoryScopeTimeLimit || got.out != 0 || got.checked == 0 {
					t.Fatalf("\nwanted:\na partial answer\ngot:\n%+v", got)
				}
				return
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", test.want, got)
			}
		})
	}

	t.Run("should give the rules' answer while scope is off, naming at most five URLs", func(t *testing.T) {
		proxy := newArmoryScopeProxy(t)
		if err := proxy.Scope.SetDefault(domain.ScopeOut); err != nil {
			t.Fatal(err)
		}
		if err := proxy.Scope.SetEnabled(false); err != nil {
			t.Fatal(err)
		}
		got := check(t, proxy, run("GET /@@x@@/@@y@@ HTTP/1.1\r\nHost: @@z@@\r\n\r\n", domain.ArmoryAttackMaelstrom, "paths.txt", "paths.txt", "hosts.txt"))
		if got.enabled || got.gap != "" || got.checked != 27 || got.out != 27 || strings.Count(got.examples, ",") != 4 {
			t.Fatalf("\nwanted:\n27 URLs out of scope, 5 named, scope off\ngot:\n%+v", got)
		}
	})

	t.Run("should return the error of a client that left", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := newArmoryScopeProxy(t).CheckArmoryRunScope(ctx, run(query, domain.ArmoryAttackHarpoon, "many.txt")); !errors.Is(err, context.Canceled) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", context.Canceled, err)
		}
	})
}
