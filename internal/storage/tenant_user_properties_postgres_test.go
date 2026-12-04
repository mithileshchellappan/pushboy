package storage

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

func TestTenantUserProperties(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenantID := createTenantResourceTestTenant(t, store)
	otherTenantID := createTenantResourceTestTenant(t, store)
	user, err := store.CreateTenantUser(ctx, tenantID, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	check := func(wantTraits, wantPreferences string) {
		t.Helper()
		properties, err := store.GetTenantUserProperties(ctx, tenantID, user.UID)
		if err != nil || string(properties.Traits) != wantTraits || string(properties.Preferences) != wantPreferences {
			t.Fatalf("get properties = %s, %s, %v", properties.Traits, properties.Preferences, err)
		}
	}
	check(`{}`, `{}`)

	updates := []TenantUserProperties{
		{Traits: json.RawMessage(`{"tier":"pro"}`)},
		{Preferences: json.RawMessage(`{"push":true}`)},
	}
	start := make(chan struct{})
	results := make(chan error, len(updates))
	for _, update := range updates {
		go func() {
			<-start
			results <- store.UpdateTenantUserProperties(ctx, tenantID, user.UID, update)
		}()
	}
	close(start)
	for range updates {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	check(`{"tier": "pro"}`, `{"push": true}`)

	for _, scope := range [][2]uuid.UUID{{otherTenantID, user.UID}, {tenantID, uuid.New()}} {
		if _, err := store.GetTenantUserProperties(ctx, scope[0], scope[1]); !errors.Is(err, Errors.NotFound) {
			t.Fatalf("out-of-scope get = %v, want NotFound", err)
		}
		if err := store.UpdateTenantUserProperties(ctx, scope[0], scope[1], updates[0]); !errors.Is(err, Errors.NotFound) {
			t.Fatalf("out-of-scope update = %v, want NotFound", err)
		}
	}

	propertyText := strings.Repeat("é", 4091)
	atLimit := `{"v": "` + propertyText + `x"}`
	overLimit := `{"v": "` + propertyText + `xx"}`
	invalidUpdates := []TenantUserProperties{
		{},
		{Traits: json.RawMessage{}},
		{Traits: json.RawMessage(`null`)},
		{Traits: json.RawMessage(`[]`)},
		{Traits: json.RawMessage(`true`)},
		{Traits: json.RawMessage(`{"v":}`)},
		{Traits: json.RawMessage(`{"v":1e131072}`)},
		{Traits: json.RawMessage(`{"v":"\u0000"}`)},
		{Traits: json.RawMessage(`{"v":"\uD800"}`)},
		{Traits: json.RawMessage("{\"v\":\"\xff\"}")},
		{Traits: json.RawMessage("{\"v\":\"test\"}\x00")},
		{Traits: json.RawMessage(`{}`), Preferences: json.RawMessage(overLimit)},
		{Traits: json.RawMessage(`{"mustNotPersist":true}`), Preferences: json.RawMessage(`{"v":[1e4097,1E-4097]}`)},
	}
	for i, update := range invalidUpdates {
		if err := store.UpdateTenantUserProperties(ctx, tenantID, user.UID, update); !errors.Is(err, ErrInvalidTenantResource) {
			t.Errorf("invalid update %d = %v, want ErrInvalidTenantResource", i, err)
		}
	}
	check(`{"tier": "pro"}`, `{"push": true}`)

	if err := store.UpdateTenantUserProperties(ctx, tenantID, user.UID, TenantUserProperties{
		Preferences: json.RawMessage(`{"v":[1.2e2,1E-2,9007199254740993,0e9000,"1e99999"]}`),
	}); err != nil {
		t.Fatal(err)
	}
	check(`{"tier": "pro"}`, `{"v": [120, 0.01, 9007199254740993, 0, "1e99999"]}`)

	if err := store.UpdateTenantUserProperties(ctx, tenantID, user.UID, TenantUserProperties{
		Traits: json.RawMessage(atLimit), Preferences: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	check(atLimit, `{}`)
}

func TestTenantUserPropertyNumberExpansion(t *testing.T) {
	tests := []struct {
		document string
		valid    bool
	}{
		{`{"v":[1.2e2,1E-2,9007199254740993,0e9000,"1e99999"]}`, true},
		{`{"v":[-1e4000,1E-4000]}`, true},
		{`{"v":[1e4097,1E-4097]}`, false},
		{`{"v":1e+9223372036854775808}`, false},
		{`{"v":1e-9223372036854775808}`, false},
	}
	for _, tt := range tests {
		if got := validTenantUserPropertyNumberExpansion(json.RawMessage(tt.document)); got != tt.valid {
			t.Errorf("valid expansion for %s = %t, want %t", tt.document, got, tt.valid)
		}
	}
}

func TestTenantUserPropertiesMigration(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Migrate(26); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenantID := createTenantResourceTestTenant(t, store)
	uid := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO users (tenant_id, uid, kind) VALUES ($1, $2, 'identified')`, tenantID, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO users (id) VALUES ('legacy-user')`); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(27); err != nil {
		t.Fatal(err)
	}
	getProperties := func() (properties TenantUserProperties, err error) {
		err = db.QueryRowContext(ctx, `SELECT traits, preferences FROM users WHERE tenant_id = $1 AND uid = $2`, tenantID, uid).
			Scan(&properties.Traits, &properties.Preferences)
		return properties, err
	}
	properties, err := getProperties()
	if err != nil || string(properties.Traits) != "{}" || string(properties.Preferences) != "{}" {
		t.Fatalf("migrated tenant user properties = %s, %s, %v", properties.Traits, properties.Preferences, err)
	}
	var legacyTraits, legacyPreferences string
	if err := db.QueryRowContext(ctx, `SELECT traits, preferences FROM users WHERE id = 'legacy-user'`).
		Scan(&legacyTraits, &legacyPreferences); err != nil || legacyTraits != "{}" || legacyPreferences != "{}" {
		t.Fatalf("migrated legacy user properties = %s, %s, %v", legacyTraits, legacyPreferences, err)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("roll back empty properties: %v", err)
	}
	if err := m.Migrate(27); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE users SET preferences = '{"x":true}' WHERE tenant_id = $1 AND uid = $2`, tenantID, uid); err != nil {
		t.Fatal(err)
	}
	err = m.Steps(-1)
	var migrationErr database.Error
	var postgresErr *pq.Error
	if !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &postgresErr) || postgresErr.Code != "55000" {
		t.Fatalf("roll back populated properties = %v, want PostgreSQL error 55000", err)
	}
	properties, err = getProperties()
	if err != nil || string(properties.Preferences) != `{"x": true}` {
		t.Fatalf("properties after blocked rollback = %s, %v", properties.Preferences, err)
	}
}
