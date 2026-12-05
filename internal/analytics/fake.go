package analytics

import (
	"github.com/tilt-dev/wmclient/pkg/analytics"
)

type FakeOpter struct {
	opt analytics.Opt
}

func NewFakeOpter(opt analytics.Opt) *FakeOpter {
	return &FakeOpter{opt: opt}
}

func (to *FakeOpter) ReadUserOpt() (analytics.Opt, error) {
	return to.opt, nil
}

var _ AnalyticsOpter = &FakeOpter{}
