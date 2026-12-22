package away

import (
	"time"

	"github.com/gin-gonic/gin"
)

// SetClock replaces the clock and makes announcements part of the request.
func (s *Service) SetClock(now func() time.Time) {
	s.now = now
	s.background = func(work func()) { work() }
}

func (h *Handler) Register(routes *gin.RouterGroup) { h.register(routes) }
