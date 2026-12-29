package storage

import (
	"errors"
	"testing"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/lib/pq"
)

func TestPostgresAdminOperatorMigration(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	store := &PostgresStore{db: db}
	requireAdminTables := func(want bool) {
		t.Helper()
		var operators, memberships bool
		err := db.QueryRowContext(ctx, `SELECT to_regclass('admin_operators') IS NOT NULL, to_regclass('admin_tenant_memberships') IS NOT NULL`).Scan(&operators, &memberships)
		if err != nil || operators != want || memberships != want {
			t.Fatalf("admin tables present = (%t, %t), want both %t: %v", operators, memberships, want, err)
		}
	}
	if err := m.Migrate(43); err != nil {
		t.Fatal(err)
	}
	var tenant Tenant
	var key string
	if err := store.BootstrapTenant(ctx, "Before operator migration", func(created Tenant, secret string) error {
		tenant, key = created, secret
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(40); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(41); err != nil {
		t.Fatal(err)
	}
	requireAdminTables(true)
	if err := m.Steps(-1); err != nil {
		t.Fatalf("roll back migration 41 with empty operator tables: %v", err)
	}
	requireAdminTables(false)
	if err := m.Migrate(43); err != nil {
		t.Fatal(err)
	}
	if access, err := store.AuthenticateServerKey(ctx, key); err != nil || access.TenantID != tenant.ID {
		t.Fatalf("preexisting tenant key after rollback = (%+v, %v)", access, err)
	}
	if err := m.Migrate(41); err != nil {
		t.Fatal(err)
	}
	requireAdminTables(true)

	const name = "alice"
	var credential string
	if err := store.BootstrapAdminOperator(ctx, name, tenant.ID, AdminManagerRole, func(value string) error {
		credential = value
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	session, err := store.StartAdminSession(ctx, name, credential, 3600)
	if err != nil {
		t.Fatal(err)
	}
	var migrationErr database.Error
	var postgresErr *pq.Error
	if err := m.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &postgresErr) || postgresErr.Code != "55000" {
		t.Fatalf("rollback with an operator = %v, want SQLSTATE 55000", err)
	}
	if version, dirty, err := m.Version(); err != nil || version != 40 || !dirty {
		t.Fatalf("refused rollback left version %d dirty %t: %v", version, dirty, err)
	}
	requireAdminTables(true)
	if err := m.Force(41); err != nil {
		t.Fatalf("restore clean marker 41: %v", err)
	}
	if operator, err := store.AuthenticateAdminSession(ctx, session); err != nil || operator != name {
		t.Fatalf("operator session did not survive refused rollback: (%q, %v)", operator, err)
	}
	if role, err := store.AdminTenantRole(ctx, name, tenant.ID); err != nil || role != AdminManagerRole {
		t.Fatalf("operator membership did not survive refused rollback: (%q, %v)", role, err)
	}
	if _, err := store.StartAdminSession(ctx, name, credential, 3600); err != nil {
		t.Fatalf("operator login did not survive refused rollback: %v", err)
	}
}
