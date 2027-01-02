package migrations

import "github.com/pressly/goose/v3"

// GoMigrations returns fresh Goose Go migration descriptors so concurrent
// providers do not share mutable global registry entries.
func GoMigrations() []*goose.Migration {
	return []*goose.Migration{
		goose.NewGoMigration(2, &goose.GoFunc{RunTx: upMigrateToBlob}, &goose.GoFunc{RunTx: downMigrateRawToBlob}),
		goose.NewGoMigration(12, &goose.GoFunc{RunTx: upClientSettings}, &goose.GoFunc{RunTx: downClientSettings}),
		goose.NewGoMigration(25, &goose.GoFunc{RunTx: upLaunchpadEntryOrder}, &goose.GoFunc{RunTx: downLaunchpadEntryOrder}),
		goose.NewGoMigration(47, &goose.GoFunc{RunTx: upProjectID}, &goose.GoFunc{RunTx: downProjectID}),
		goose.NewGoMigration(57, &goose.GoFunc{RunTx: upWaypointHostsText}, nil),
		goose.NewGoMigration(58, &goose.GoFunc{RunTx: upDocumentFingerprintHashes}, &goose.GoFunc{RunTx: downDocumentFingerprintHashes}),
	}
}
