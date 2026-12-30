package domain

import "errors"

// ErrNewerMarasi means a database was migrated by a newer Marasi than this
// build. Nothing in it is changed.
var ErrNewerMarasi = errors.New("last used by a newer version of Marasi")
