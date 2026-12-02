package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegistrationBackfillRejectsUnsafeInput(t *testing.T) {
	const tenant = "c293b86f-a95b-4c7e-b8a0-0e91f503c3cd"
	const header = "lane,legacy_registration_id,legacy_user_id,user_uid,provider_config_id"
	const secret = "private-endpoint-value"
	for _, tc := range []struct {
		name, tenant, contents, want string
	}{
		{"zero tenant", "00000000-0000-0000-0000-000000000000", header, "tenant must be"},
		{"noncanonical tenant", strings.ToUpper(tenant), header, "tenant must be"},
		{"malformed header", tenant, `"` + secret, "must begin with the CSV header"},
		{"wrong header", tenant, "lane,legacy_registration_id,legacy_user_id,user_uid," + secret, "must begin with the CSV header"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), secret+".csv")
			if err := os.WriteFile(path, []byte(tc.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			err := runRegistrationBackfill(tc.tenant, path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatal("mapping file path or contents appeared in the diagnostic")
			}
		})
	}
}
