package main

import (
	"testing"

	"github.com/mithileshchellappan/pushboy/internal/config"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestInitTenantProviderStoreStartupValidation(t *testing.T) {
	store := &storage.PostgresStore{}

	if providers, err := initTenantProviderStore(store, &config.Config{}); err != nil || providers == nil {
		t.Fatalf("both unset: providers=%v err=%v, want non-nil store and nil err", providers, err)
	}

	validCfg := &config.Config{
		ProviderEncryptionActiveKeyID: "k1",
		ProviderEncryptionKeys:        `{"k1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`,
	}
	if providers, err := initTenantProviderStore(store, validCfg); err != nil || providers == nil {
		t.Fatalf("valid config: providers=%v err=%v, want non-nil store and nil err", providers, err)
	}

	for _, tc := range []struct {
		name string
		cfg  *config.Config
	}{
		{
			name: "active key missing from map",
			cfg: &config.Config{
				ProviderEncryptionActiveKeyID: "k2",
				ProviderEncryptionKeys:        `{"k1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`,
			},
		},
		{
			name: "active key set without map",
			cfg: &config.Config{
				ProviderEncryptionActiveKeyID: "k1",
			},
		},
		{
			name: "map set without active key",
			cfg: &config.Config{
				ProviderEncryptionKeys: `{"k1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`,
			},
		},
		{
			name: "malformed key map",
			cfg: &config.Config{
				ProviderEncryptionActiveKeyID: "k1",
				ProviderEncryptionKeys:        `{invalid`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := initTenantProviderStore(store, tc.cfg); err == nil {
				t.Fatalf("expected startup validation error for %s, got nil", tc.name)
			}
		})
	}
}
