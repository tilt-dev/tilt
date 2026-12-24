package analytics

import (
	"os"
)

// The URL that analytics are reported to. If unset, Tilt doesn't send analytics.
const URLEnvVar = "TILT_ANALYTICS_URL"

var disableAnalyticsEnvVars = []string{
	// Tilt-only analytics disabling
	"TILT_DISABLE_ANALYTICS",

	// https://consoledonottrack.com/
	"DO_NOT_TRACK",

	// We care about the number of humans using Tilt, not the number of CI machines
	"CI",
}

// Analytics are disabled unless the environment has an analytics URL
// and none of the disabling variables.
func IsAnalyticsDisabledFromEnv() bool {
	if os.Getenv(URLEnvVar) == "" {
		return true
	}
	for _, key := range disableAnalyticsEnvVars {
		if os.Getenv(key) != "" {
			return true
		}
	}
	return false
}
