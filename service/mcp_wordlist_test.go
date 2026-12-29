package service

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tfkr-ae/marasi/wordlist"
)

func TestMCPWordlistTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, dir, _ := newProjectOpenServer(t)
	manager, err := wordlist.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.proxy.WordlistManager = manager
	client := newMCPTestClient(t, server)
	names := func(list wordlistList) []string {
		var names []string
		for _, item := range list.Items {
			names = append(names, item.Name)
		}
		return names
	}

	t.Run("should move the file at path into the wordlists", func(t *testing.T) {
		source := filepath.Join(t.TempDir(), "moved.txt")
		if err := os.WriteFile(source, []byte("one\ntwo\n"), 0600); err != nil {
			t.Fatal(err)
		}
		added := mcpCall[wordlistList](t, client, "wordlist_add", map[string]any{"path": source})
		if !slices.Contains(names(added), "moved.txt") {
			t.Fatalf("\nwanted:\nmoved.txt listed\ngot:\n%v", added)
		}
		if _, err := os.Stat(source); !os.IsNotExist(err) {
			t.Fatalf("\nwanted:\nthe source file gone\ngot:\n%v", err)
		}
	})

	t.Run("should add a wordlist from its name and base64 content, byte for byte", func(t *testing.T) {
		content := []byte("caf\xe9\n<&>\n")
		mcpCall[wordlistList](t, client, "wordlist_add", map[string]any{"name": "a b#%.txt", "content": content})
		got, err := os.ReadFile(filepath.Join(dir, "wordlists", "a b#%.txt"))
		if err != nil || string(got) != string(content) {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q, %v", content, got, err)
		}
		mcpCall[wordlistList](t, client, "wordlist_add", map[string]any{"name": "empty.txt", "content": ""})
	})

	t.Run("should refuse anything but path, or name and content", func(t *testing.T) {
		for _, arguments := range []map[string]any{
			{},
			{"name": "x.txt"},
			{"name": "x.txt", "content": nil},
			{"content": "eA=="},
			{"path": "/tmp/x.txt", "name": "x.txt"},
			{"path": "/tmp/x.txt", "content": "eA=="},
			{"path": "/tmp/x.txt", "name": "x.txt", "content": "eA=="},
			{"name": "x.txt", "content": "not base64!"},
		} {
			client.refuse(t, "wordlist_add", arguments, "invalid_arguments")
		}
		if list := mcpCall[wordlistList](t, client, "wordlist_list", nil); slices.Contains(names(list), "x.txt") {
			t.Fatalf("\nwanted:\nno x.txt\ngot:\n%v", list)
		}
	})

	t.Run("should pass on the route's refusals", func(t *testing.T) {
		arguments := map[string]any{"name": "twice.txt", "content": []byte("one\n")}
		client.call(t, "wordlist_add", arguments)
		client.refuse(t, "wordlist_add", arguments, "wordlist_already_exists")
		client.refuse(t, "wordlist_add", map[string]any{"path": "relative.txt"}, "invalid_wordlist_request")
		client.refuse(t, "wordlist_add", map[string]any{"path": filepath.Join(t.TempDir(), "missing.txt")}, "not_found")
		client.refuse(t, "wordlist_add", map[string]any{"name": "../up.txt", "content": "eA=="}, "invalid_wordlist_request")
	})

	t.Run("should preview and remove a wordlist", func(t *testing.T) {
		client.call(t, "wordlist_add", map[string]any{"name": "words.txt", "content": []byte("one\ntwo\nthree\n")})
		preview := mcpCall[wordlistPreview](t, client, "wordlist_preview", map[string]any{"name": "words.txt", "limit": 2})
		if !slices.Equal(preview.Items, []string{"one", "two"}) {
			t.Fatalf("\nwanted:\none, two\ngot:\n%v", preview.Items)
		}
		client.refuse(t, "wordlist_preview", map[string]any{"name": "words.txt", "limit": 101}, "invalid_wordlist_request")
		if left := mcpCall[wordlistList](t, client, "wordlist_remove", map[string]any{"name": "words.txt"}); slices.Contains(names(left), "words.txt") {
			t.Fatalf("\nwanted:\nno words.txt\ngot:\n%v", left)
		}
		client.refuse(t, "wordlist_remove", map[string]any{"name": "words.txt"}, "not_found")
	})
}
