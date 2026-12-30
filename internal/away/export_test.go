package away

import "time"

func (s *Service) SetClock(now func() time.Time) { s.now = now }
