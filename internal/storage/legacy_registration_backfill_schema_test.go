package storage

import (
	"path/filepath"
	"testing"

	"github.com/golang-migrate/migrate/v4/source"
)

func TestLegacyRegistrationBackfillSchemaVersion(t *testing.T) {
	paths, err := filepath.Glob("../../db/migrations/postgres/*.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("no PostgreSQL up migrations found")
	}
	var latest uint
	for _, path := range paths {
		migration, err := source.DefaultParse(filepath.Base(path))
		if err != nil {
			t.Fatalf("invalid migration filename %s: %v", path, err)
		}
		latest = max(latest, migration.Version)
	}
	if latest != legacyRegistrationBackfillSchemaVersion {
		t.Errorf("legacy registration backfill requires schema %d, latest migration is %d; review backfill SQL and verify against the new schema before updating the required version", legacyRegistrationBackfillSchemaVersion, latest)
	}
}
