package scope

import (
	"errors"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

var errStorage = errors.New("storage failed")

// failingRepository stores rules and fails the insert numbered failAt.
type failingRepository struct {
	domain.ScopeRepository
	rules   []domain.ScopeRule
	inserts int
	failAt  int
}

func (r *failingRepository) InsertScopeRule(rule domain.ScopeRule) (int64, error) {
	r.inserts++
	if r.inserts == r.failAt {
		return 0, errStorage
	}
	rule.ID = int64(r.inserts)
	r.rules = append(r.rules, rule)
	return rule.ID, nil
}

func TestMergeGlobals_PartialFailure(t *testing.T) {
	t.Run("should keep the copies stored before a failure, so a retry adds only the rest", func(t *testing.T) {
		repo := &failingRepository{failAt: 2}
		store := NewMemory()
		store.repo = repo
		announced := 0
		store.OnChange(func(*Store, State) { announced++ })
		globals := []domain.ScopeRule{
			{OwnerID: "one", Action: domain.ScopeInclude, Host: "one.test", Enabled: true},
			{OwnerID: "two", Action: domain.ScopeInclude, Host: "two.test", Enabled: true},
		}

		changed, err := store.MergeGlobals(globals)
		if !changed || !errors.Is(err, errStorage) || len(store.State().Rules) != 1 || announced != 1 {
			t.Fatalf("\nwanted:\nchanged, the storage error, 1 rule, 1 announcement\ngot:\n%v, %v, %v, %d", changed, err, store.State().Rules, announced)
		}
		if _, err := store.MergeGlobals(globals); err != nil {
			t.Fatal(err)
		}
		if len(repo.rules) != 2 || len(store.State().Rules) != 2 {
			t.Fatalf("\nwanted:\n2 rules stored and live\ngot:\n%v and %v", repo.rules, store.State().Rules)
		}
	})
}
