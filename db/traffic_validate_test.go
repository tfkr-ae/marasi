package db

import (
	"errors"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

func TestValidateTrafficQuery(t *testing.T) {
	t.Parallel()
	t.Run("should validate with no database at all", func(t *testing.T) {
		if err := ValidateTrafficQuery(`host = "a" AND status_code >= 400`, []string{"image/*", "text/css"}, nil, ""); err != nil {
			t.Fatalf("\nwanted:\nno error\ngot:\n%v", err)
		}
		err := ValidateTrafficQuery(`stauts = 5`, nil, nil, "")
		var queryErr *domain.QueryError
		if !errors.As(err, &queryErr) || queryErr.Position != 1 || queryErr.Message != `unknown field "stauts"` {
			t.Fatalf("\nwanted:\nunknown field \"stauts\" at position 1\ngot:\n%T %v", err, err)
		}
	})

	t.Run("should report an invalid order_by at its position as ListTraffic does", func(t *testing.T) {
		repo := setupTestDB(t)

		for _, test := range []struct {
			orderBy  string
			position int
		}{
			{"hots", 1},
			{"host asc", 6},
			{"host desc desc", 11},
			{"host, path", 5},
			{"  length  sideways", 11},
			{"note", 1},
		} {
			t.Run(test.orderBy, func(t *testing.T) {
				_, listErr := repo.ListTraffic(domain.TrafficQuery{OrderBy: test.orderBy, Limit: 1})
				var want *domain.QueryError
				if !errors.As(listErr, &want) || want.Position != test.position {
					t.Fatalf("\nwanted:\n*domain.QueryError at %d\ngot:\n%T %v", test.position, listErr, listErr)
				}
				err := ValidateTrafficQuery(``, nil, nil, test.orderBy)
				var got *domain.QueryError
				if !errors.As(err, &got) || *got != *want {
					t.Fatalf("\nwanted:\n%+v\ngot:\n%T %v", *want, err, err)
				}
			})
		}
		for _, orderBy := range []string{"", "requested_at", "requested_at desc", " method ", "host", "path desc", "status_code", "content_type desc", "length"} {
			if err := ValidateTrafficQuery(``, nil, nil, orderBy); err != nil {
				t.Fatalf("\nwanted:\nno error for %q\ngot:\n%v", orderBy, err)
			}
		}
	})

	t.Run("should name an invalid exclusion value", func(t *testing.T) {
		err := ValidateTrafficQuery(``, []string{"text/html", "*/json"}, nil, "")

		var queryErr *domain.QueryError
		if !errors.As(err, &queryErr) {
			t.Fatalf("\nwanted:\n*domain.QueryError\ngot:\n%T %v", err, err)
		}
		if !strings.Contains(queryErr.Message, `"*/json"`) {
			t.Fatalf("\nwanted message naming:\n\"*/json\"\ngot:\n%s", queryErr.Message)
		}
	})
}
