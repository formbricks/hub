package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/config"
)

func TestPreflightRequiresExplicitConfigurationAndAcceptsTheTestDatabaseURL(t *testing.T) {
	for _, test := range []struct {
		name, url string
		valid     bool
	}{
		{"explicit value equal to the development default", config.DefaultDatabaseURL, true},
		{"another explicit value", "postgres://localhost:9999/preflight_fixture?sslmode=disable", true},
		{"missing configuration", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("DATABASE_URL", test.url)

			cfg, err := loadPreflightConfig()
			if !test.valid {
				require.ErrorIs(t, err, errPreflightConfiguration)

				return
			}

			require.NoError(t, err)
			require.Equal(t, test.url, cfg.Database.URL)
		})
	}
}
