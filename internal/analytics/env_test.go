package analytics

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsAnalyticsDisabledFromEnv(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      map[string]string
		disabled bool
	}{
		{"default", nil, true},
		{"url", map[string]string{URLEnvVar: "http://localhost:9988"}, false},
		{"url and do not track", map[string]string{URLEnvVar: "http://localhost:9988", "DO_NOT_TRACK": "1"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(URLEnvVar, "")
			for _, key := range disableAnalyticsEnvVars {
				t.Setenv(key, "")
			}
			for key, val := range tc.env {
				t.Setenv(key, val)
			}
			assert.Equal(t, tc.disabled, IsAnalyticsDisabledFromEnv())
		})
	}
}
