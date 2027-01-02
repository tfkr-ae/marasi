package armory

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
	"github.com/tfkr-ae/marasi/wordlist"
)

type testAttackWordlistProvider struct {
	wordlist.Provider
	entries        []string
	entriesByName  map[string][]string
	openErr        error
	openErrByName  map[string]error
	readErr        error
	readErrByName  map[string]error
	closeErr       error
	closeErrByName map[string]error
	opened         []string
	created        []*testAttackWordlistIterator
}

type testAttackWordlistIterator struct {
	entries  []string
	index    int
	err      error
	closeErr error
	closed   bool
}

func (provider *testAttackWordlistProvider) Open(name string) (wordlist.Iterator, error) {
	provider.opened = append(provider.opened, name)
	if provider.openErr != nil {
		return nil, provider.openErr
	}
	if err := provider.openErrByName[name]; err != nil {
		return nil, err
	}

	entries := provider.entries
	if configured, exists := provider.entriesByName[name]; exists {
		entries = configured
	}
	readErr := provider.readErr
	if configured, exists := provider.readErrByName[name]; exists {
		readErr = configured
	}
	closeErr := provider.closeErr
	if configured, exists := provider.closeErrByName[name]; exists {
		closeErr = configured
	}

	iterator := &testAttackWordlistIterator{
		entries:  entries,
		index:    -1,
		err:      readErr,
		closeErr: closeErr,
	}
	provider.created = append(provider.created, iterator)
	return iterator, nil
}

func (iterator *testAttackWordlistIterator) Scan() bool {
	iterator.index++
	return iterator.index < len(iterator.entries)
}

func (iterator *testAttackWordlistIterator) Text() string {
	return iterator.entries[iterator.index]
}

func (iterator *testAttackWordlistIterator) Err() error {
	return iterator.err
}

func (iterator *testAttackWordlistIterator) Close() error {
	iterator.closed = true
	return iterator.closeErr
}

func TestManager_ProduceHarpoon(t *testing.T) {
	t.Run("should apply each wordlist entry to each template position in turn", func(t *testing.T) {
		provider := &testAttackWordlistProvider{entries: []string{"one", "", "two"}}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 6),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackHarpoon, []string{"words.txt"})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		close(execution.requests)
		got := make([]string, 0, 6)
		for request := range execution.requests {
			got = append(got, request)
		}

		want := []string{
			"username=one&password=secret",
			"username=&password=secret",
			"username=two&password=secret",
			"username=admin&password=one",
			"username=admin&password=",
			"username=admin&password=two",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}

		wantOpened := []string{"words.txt", "words.txt"}
		if !reflect.DeepEqual(provider.opened, wantOpened) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantOpened, provider.opened)
		}
		for _, iterator := range provider.created {
			if !iterator.closed {
				t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
			}
		}
	})

	t.Run("should apply each position wordlist to its own template position in turn", func(t *testing.T) {
		provider := &testAttackWordlistProvider{
			entriesByName: map[string][]string{
				"users.txt":     {"alice", "", "bob"},
				"passwords.txt": {"pass1", "pass2"},
			},
		}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 5),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackHarpoon, []string{"users.txt", "passwords.txt"})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		close(execution.requests)
		got := make([]string, 0, 5)
		for request := range execution.requests {
			got = append(got, request)
		}

		want := []string{
			"username=alice&password=secret",
			"username=&password=secret",
			"username=bob&password=secret",
			"username=admin&password=pass1",
			"username=admin&password=pass2",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}

		wantOpened := []string{"users.txt", "passwords.txt"}
		if !reflect.DeepEqual(provider.opened, wantOpened) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantOpened, provider.opened)
		}
		for _, iterator := range provider.created {
			if !iterator.closed {
				t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
			}
		}
	})

	t.Run("should reject a harpoon wordlist count that matches neither 1 nor position count", func(t *testing.T) {
		provider := &testAttackWordlistProvider{entries: []string{"one"}}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("a=@@1@@&b=@@2@@&c=@@3@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 1),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackHarpoon, []string{"first.txt", "second.txt"})
		if err == nil || !strings.Contains(err.Error(), "harpoon requires either one wordlist or one wordlist per template position") {
			t.Fatalf("\nwanted:\nharpoon wordlist count error\ngot:\n%v", err)
		}
		if len(provider.opened) != 0 {
			t.Fatalf("\nwanted:\nno wordlists opened\ngot:\n%v", provider.opened)
		}
	})
}

func TestManager_ProduceBroadside(t *testing.T) {
	t.Run("should apply each wordlist entry to every template position", func(t *testing.T) {
		provider := &testAttackWordlistProvider{entries: []string{"one", "", "two"}}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 3),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackBroadside, []string{"words.txt"})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		close(execution.requests)
		got := make([]string, 0, 3)
		for request := range execution.requests {
			got = append(got, request)
		}

		want := []string{
			"username=one&password=one",
			"username=&password=",
			"username=two&password=two",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}

		wantOpened := []string{"words.txt"}
		if !reflect.DeepEqual(provider.opened, wantOpened) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantOpened, provider.opened)
		}
		if !provider.created[0].closed {
			t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
		}
	})
}

func TestManager_ProduceTandem(t *testing.T) {
	t.Run("should advance each position wordlist together", func(t *testing.T) {
		provider := &testAttackWordlistProvider{
			entriesByName: map[string][]string{
				"users.txt":     {"alice", "", "bob"},
				"passwords.txt": {"pass1", "pass2", "pass3"},
			},
		}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 3),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackTandem, []string{"users.txt", "passwords.txt"})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		close(execution.requests)
		got := make([]string, 0, 3)
		for request := range execution.requests {
			got = append(got, request)
		}

		want := []string{
			"username=alice&password=pass1",
			"username=&password=pass2",
			"username=bob&password=pass3",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}

		wantOpened := []string{"users.txt", "passwords.txt"}
		if !reflect.DeepEqual(provider.opened, wantOpened) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantOpened, provider.opened)
		}
		for _, iterator := range provider.created {
			if !iterator.closed {
				t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
			}
		}
	})

	t.Run("should stop when the shortest wordlist ends", func(t *testing.T) {
		provider := &testAttackWordlistProvider{
			entriesByName: map[string][]string{
				"users.txt":     {"alice"},
				"passwords.txt": {"pass1", "pass2"},
			},
		}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 1),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackTandem, []string{"users.txt", "passwords.txt"})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		close(execution.requests)
		got := make([]string, 0, 1)
		for request := range execution.requests {
			got = append(got, request)
		}
		want := []string{"username=alice&password=pass1"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
	})

	t.Run("should return an error if no wordlists are provided", func(t *testing.T) {
		manager := &Manager{wordlists: &testAttackWordlistProvider{}}
		tmpl, err := parseFramedTemplate("value=@@fallback@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 1),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackTandem, nil)
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "tandem requires at least one wordlist") {
			t.Fatalf("\nwanted:\nerror containing 'tandem requires at least one wordlist'\ngot:\n%v", err)
		}
	})

	t.Run("should close opened wordlists if another wordlist cannot be opened", func(t *testing.T) {
		provider := &testAttackWordlistProvider{
			openErrByName: map[string]error{
				"passwords.txt": errors.New("open failed"),
			},
		}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 1),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackTandem, []string{"users.txt", "passwords.txt"})
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "opening wordlist passwords.txt") {
			t.Fatalf("\nwanted:\nerror containing 'opening wordlist passwords.txt'\ngot:\n%v", err)
		}
		if !provider.created[0].closed {
			t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
		}
	})

	t.Run("should return an error if a wordlist cannot be read", func(t *testing.T) {
		provider := &testAttackWordlistProvider{readErr: errors.New("read failed")}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 1),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackTandem, []string{"users.txt", "passwords.txt"})
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "reading wordlist users.txt") {
			t.Fatalf("\nwanted:\nerror containing 'reading wordlist users.txt'\ngot:\n%v", err)
		}
		for _, iterator := range provider.created {
			if !iterator.closed {
				t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
			}
		}
	})

	t.Run("should return an error if a wordlist cannot be closed", func(t *testing.T) {
		provider := &testAttackWordlistProvider{closeErr: errors.New("close failed")}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 1),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackTandem, []string{"users.txt", "passwords.txt"})
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "closing wordlist users.txt") {
			t.Fatalf("\nwanted:\nerror containing 'closing wordlist users.txt'\ngot:\n%v", err)
		}
		for _, iterator := range provider.created {
			if !iterator.closed {
				t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
			}
		}
	})
}

func TestManager_ProduceMaelstrom(t *testing.T) {
	t.Run("should generate every combination of the position wordlists", func(t *testing.T) {
		provider := &testAttackWordlistProvider{
			entriesByName: map[string][]string{
				"users.txt":     {"alice", "bob"},
				"passwords.txt": {"pass1", "", "pass2"},
			},
		}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 6),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackMaelstrom, []string{"users.txt", "passwords.txt"})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		close(execution.requests)
		got := make([]string, 0, 6)
		for request := range execution.requests {
			got = append(got, request)
		}

		want := []string{
			"username=alice&password=pass1",
			"username=alice&password=",
			"username=alice&password=pass2",
			"username=bob&password=pass1",
			"username=bob&password=",
			"username=bob&password=pass2",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}

		wantOpened := []string{"users.txt", "passwords.txt", "passwords.txt"}
		if !reflect.DeepEqual(provider.opened, wantOpened) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantOpened, provider.opened)
		}
		for _, iterator := range provider.created {
			if !iterator.closed {
				t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
			}
		}
	})

	t.Run("should return an error if no wordlists are provided", func(t *testing.T) {
		manager := &Manager{wordlists: &testAttackWordlistProvider{}}
		tmpl, err := parseFramedTemplate("value=@@fallback@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 1),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackMaelstrom, nil)
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "maelstrom requires at least one wordlist") {
			t.Fatalf("\nwanted:\nerror containing 'maelstrom requires at least one wordlist'\ngot:\n%v", err)
		}
	})

	t.Run("should close outer wordlists if an inner wordlist cannot be opened", func(t *testing.T) {
		provider := &testAttackWordlistProvider{
			entriesByName: map[string][]string{
				"users.txt": {"alice"},
			},
			openErrByName: map[string]error{
				"passwords.txt": errors.New("open failed"),
			},
		}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 1),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackMaelstrom, []string{"users.txt", "passwords.txt"})
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "opening wordlist passwords.txt") {
			t.Fatalf("\nwanted:\nerror containing 'opening wordlist passwords.txt'\ngot:\n%v", err)
		}
		if !provider.created[0].closed {
			t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
		}
	})

	t.Run("should return an error if an inner wordlist cannot be read", func(t *testing.T) {
		provider := &testAttackWordlistProvider{
			entriesByName: map[string][]string{
				"users.txt": {"alice"},
			},
			readErrByName: map[string]error{
				"passwords.txt": errors.New("read failed"),
			},
		}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 1),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackMaelstrom, []string{"users.txt", "passwords.txt"})
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "reading wordlist passwords.txt") {
			t.Fatalf("\nwanted:\nerror containing 'reading wordlist passwords.txt'\ngot:\n%v", err)
		}
		for _, iterator := range provider.created {
			if !iterator.closed {
				t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
			}
		}
	})

	t.Run("should return an error if an inner wordlist cannot be closed", func(t *testing.T) {
		provider := &testAttackWordlistProvider{
			entriesByName: map[string][]string{
				"users.txt": {"alice"},
			},
			closeErrByName: map[string]error{
				"passwords.txt": errors.New("close failed"),
			},
		}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("username=@@admin@@&password=@@secret@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		execution := &execution{
			requests: make(chan string, 1),
			ctx:      context.Background(),
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackMaelstrom, []string{"users.txt", "passwords.txt"})
		if err == nil {
			t.Fatal("\nwanted:\nerror\ngot:\nnil")
		}
		if !strings.Contains(err.Error(), "closing wordlist passwords.txt") {
			t.Fatalf("\nwanted:\nerror containing 'closing wordlist passwords.txt'\ngot:\n%v", err)
		}
		for _, iterator := range provider.created {
			if !iterator.closed {
				t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
			}
		}
	})

	t.Run("should stop when the execution is cancelled", func(t *testing.T) {
		provider := &testAttackWordlistProvider{entries: []string{"one"}}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("value=@@fallback@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		execution := &execution{
			requests: make(chan string),
			ctx:      ctx,
		}

		err = manager.produceAttack(execution, tmpl, domain.ArmoryAttackMaelstrom, []string{"words.txt"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", context.Canceled, err)
		}
		if len(provider.created) != 0 {
			t.Fatalf("\nwanted:\n0 opened iterators\ngot:\n%d", len(provider.created))
		}
	})
}

func TestManager_ProduceErrors(t *testing.T) {
	producers := []struct {
		name    string
		produce func(*Manager, *execution, *armoryTemplate) error
	}{
		{"harpoon", func(m *Manager, e *execution, tmpl *armoryTemplate) error {
			return m.produceAttack(e, tmpl, domain.ArmoryAttackHarpoon, []string{"words.txt"})
		}},
		{"broadside", func(m *Manager, e *execution, tmpl *armoryTemplate) error {
			return m.produceAttack(e, tmpl, domain.ArmoryAttackBroadside, []string{"words.txt"})
		}},
		{"tandem", func(m *Manager, e *execution, tmpl *armoryTemplate) error {
			return m.produceAttack(e, tmpl, domain.ArmoryAttackTandem, []string{"words.txt"})
		}},
		{"maelstrom", func(m *Manager, e *execution, tmpl *armoryTemplate) error {
			return m.produceAttack(e, tmpl, domain.ArmoryAttackMaelstrom, []string{"words.txt"})
		}},
	}
	tests := []struct {
		name       string
		provider   testAttackWordlistProvider
		template   string
		wantOpened int
		want       string
	}{
		{"should return an error if the wordlist cannot be opened", testAttackWordlistProvider{openErr: errors.New("open failed")}, "value=@@fallback@@", 0, "opening wordlist words.txt"},
		{"should return an error if the wordlist cannot be read", testAttackWordlistProvider{readErr: errors.New("read failed")}, "value=@@fallback@@", 1, "reading wordlist words.txt"},
		{"should return an error if the wordlist cannot be closed", testAttackWordlistProvider{closeErr: errors.New("close failed")}, "value=@@fallback@@", 1, "closing wordlist words.txt"},
		{"should return an error if the template cannot be rendered", testAttackWordlistProvider{entries: []string{"one"}}, `{{index "x" 2}}@@value@@`, 1, "rendering armory template"},
	}
	run := func(t *testing.T, ctx context.Context, provider *testAttackWordlistProvider, template string, wantOpened int, produce func(*Manager, *execution, *armoryTemplate) error) error {
		t.Helper()
		tmpl, err := parseFramedTemplate(template, stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		err = produce(&Manager{wordlists: provider}, &execution{requests: make(chan string), ctx: ctx}, tmpl)
		if len(provider.created) != wantOpened {
			t.Fatalf("\nwanted:\n%d opened iterators\ngot:\n%d", wantOpened, len(provider.created))
		}
		for _, iterator := range provider.created {
			if !iterator.closed {
				t.Fatal("\nwanted:\nclosed iterator\ngot:\nopen iterator")
			}
		}
		return err
	}
	for _, producer := range producers {
		for _, tt := range tests {
			t.Run(tt.name+" by "+producer.name, func(t *testing.T) {
				err := run(t, context.Background(), &tt.provider, tt.template, tt.wantOpened, producer.produce)
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("\nwanted:\nerror containing %q\ngot:\n%v", tt.want, err)
				}
			})
		}
		// Maelstrom checks for cancellation before it opens a wordlist.
		if producer.name == "maelstrom" {
			continue
		}
		t.Run("should stop when the execution is cancelled in "+producer.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := run(t, ctx, &testAttackWordlistProvider{entries: []string{"one"}}, "value=@@fallback@@", 1, producer.produce)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", context.Canceled, err)
			}
		})
	}
}
