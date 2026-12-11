package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func runAdminOperatorCommand(ctx context.Context, store *storage.PostgresStore, output io.Writer, args []string) error {
	handoff := func(credential string) error {
		_, err := fmt.Fprintf(output, "login_credential: %s\n", credential)
		return err
	}
	if args[0] == "rotate-operator-credential" {
		return store.RotateAdminLogin(ctx, args[1], handoff)
	}
	tenantID, err := uuid.Parse(args[2])
	if err != nil || tenantID == uuid.Nil || tenantID.String() != args[2] {
		return errors.New("tenant must be a nonzero lowercase hyphenated UUID")
	}
	if args[0] == "revoke-operator-membership" {
		removed, err := store.RevokeAdminMembership(ctx, args[1], tenantID)
		if err != nil {
			return err
		}
		status := "membership already absent"
		if removed {
			status = "membership revoked"
		}
		if _, err := fmt.Fprintln(output, status); err != nil {
			log.Printf("%s (could not write status to stdout: %v)", status, err)
		}
		return nil
	}
	return store.BootstrapAdminOperator(ctx, args[1], tenantID, args[3], handoff)
}
