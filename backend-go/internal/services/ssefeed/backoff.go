package ssefeed

// NextPollDelay mirrors backend/app/services/poll_backoff.py:next_poll_delay.
func NextPollDelay(baseInterval, currentDelay float64, changed bool, maxBackoffSeconds float64) float64 {
	base := max(0.0, baseInterval)
	capDelay := max(base, maxBackoffSeconds)
	if changed {
		return base
	}
	return min(capDelay, max(base, currentDelay*2.0))
}
