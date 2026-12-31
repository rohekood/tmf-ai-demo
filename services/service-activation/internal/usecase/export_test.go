package usecase

import "time"

// SetClock replaces the service's clock, so a test can let the retry budget run out.
func (s *Service) SetClock(now func() time.Time) { s.now = now }
