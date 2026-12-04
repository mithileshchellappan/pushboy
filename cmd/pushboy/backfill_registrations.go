package main

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func runRegistrationBackfill(tenantArg, mappingPath string) error {
	tenantID, err := uuid.Parse(tenantArg)
	if err != nil || tenantID == uuid.Nil || tenantID.String() != tenantArg {
		return errors.New("tenant must be a nonzero lowercase, hyphenated UUID")
	}

	file, err := os.Open(mappingPath)
	if err != nil {
		return errors.New("could not open mapping file")
	}
	defer func() { _ = file.Close() }()

	const header = "lane,legacy_registration_id,legacy_user_id,user_uid,provider_config_id"
	reader := csv.NewReader(file)
	reader.FieldsPerRecord = 5
	fields, err := reader.Read()
	if err != nil || !slices.Equal(fields, strings.Split(header, ",")) {
		return fmt.Errorf("mapping file must begin with the CSV header %s", header)
	}

	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return errors.New("set DATABASE_URL to the migrated database")
	}
	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		return errors.New("could not open database; check DATABASE_URL")
	}
	defer func() { _ = db.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mapped, alreadyMapped, err := storage.BackfillLegacyRegistrations(ctx, db, tenantID, reader)
	if err != nil {
		return err
	}
	fmt.Printf("mapped: %d\nalready_mapped: %d\n", mapped, alreadyMapped)
	return nil
}
