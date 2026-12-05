package analytics

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	tiltanalytics "github.com/tilt-dev/tilt/internal/analytics"
	"github.com/tilt-dev/tilt/internal/store"
	"github.com/tilt-dev/wmclient/pkg/analytics"
)

func TestReportOnOptIn(t *testing.T) {
	to := tiltanalytics.NewFakeOpter(analytics.OptOut)
	mem, a := tiltanalytics.NewMemoryTiltAnalyticsForTest(to)

	cmdUpTags := CmdTags(map[string]string{"watch": "true"})
	au := NewAnalyticsUpdater(a, cmdUpTags, store.EngineModeUp)
	st := store.NewTestingStore()
	setTiltfileOpt(st, analytics.OptIn)
	_ = au.OnChange(context.Background(), st, store.LegacyChangeSummary())

	if assert.Equal(t, 1, len(mem.Counts)) {
		assert.Equal(t, "cmd.up", mem.Counts[0].Name)
		assert.Equal(t, "true", mem.Counts[0].Tags["watch"])
	}

	// opt-out then back in again, and make sure it doesn't get re-reported.
	setTiltfileOpt(st, analytics.OptOut)
	_ = au.OnChange(context.Background(), st, store.LegacyChangeSummary())

	setTiltfileOpt(st, analytics.OptIn)
	_ = au.OnChange(context.Background(), st, store.LegacyChangeSummary())
	assert.Equal(t, 1, len(mem.Counts))
}

func setTiltfileOpt(st *store.TestingStore, opt analytics.Opt) {
	state := st.LockMutableStateForTesting()
	defer st.UnlockMutableState()
	state.AnalyticsTiltfileOpt = opt
}
