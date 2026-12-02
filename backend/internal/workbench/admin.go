package workbench

import "time"

// CurrentQuotaWindow identifies the allowance period used to record gateway usage.
func (s *Service) CurrentQuotaWindow(now time.Time) (period string, startsOn time.Time, limit *int64) {
	period = "month"
	if s != nil {
		period = s.config.TokenQuotaPeriod
		if s.config.TokenQuota > 0 {
			value := s.config.TokenQuota
			limit = &value
		}
	}
	startsOn, _ = quotaDates(now.UTC(), period)
	return
}
