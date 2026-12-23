package away

import (
	"time"

	"github.com/gin-gonic/gin"
)

func (s *Service) SetClock(now func() time.Time) { s.now = now }

func (h *Handler) Register(routes *gin.RouterGroup) { h.register(routes) }
