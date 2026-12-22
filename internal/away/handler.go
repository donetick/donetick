package away

import (
	"strconv"

	auth "donetick.com/core/internal/auth"
	awModel "donetick.com/core/internal/away/model"
	uModel "donetick.com/core/internal/user/model"
	"donetick.com/core/logging"
	"github.com/gin-gonic/gin"
)

type Handler struct {
	service *Service
}

func NewHandler(service *Service) *Handler { return &Handler{service: service} }

// currentUser deliberately ignores impersonation: these responses name tasks, and
// only what the signed-in user can see themselves may be shown to them.
func currentUser(c *gin.Context) (*uModel.UserDetails, bool) {
	user, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(401, gin.H{"error": "Authentication failed"})
	}
	return user, ok
}

func respondError(c *gin.Context, err error) {
	status, message := statusOf(err)
	if status == 500 {
		logging.FromContext(c).Errorw("Away request failed", "error", err)
	}
	c.JSON(status, gin.H{"error": message})
}

func periodID(c *gin.Context) (int, bool) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(400, gin.H{"error": "Invalid ID"})
		return 0, false
	}
	return id, true
}

// getAway godoc
//
//	@Summary		Get who is away
//	@Description	Retrieves the scheduled and active time away of everybody in the circle. Choices are limited to tasks the current user can see
//	@Tags			away
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Success		200	{object}	map[string][]awModel.Period	"res: array of time away"
//	@Failure		401	{object}	map[string]string			"error: Authentication failed"
//	@Failure		500	{object}	map[string]string			"error: Something went wrong"
//	@Router			/away [get]
func (h *Handler) getAway(c *gin.Context) {
	user, ok := currentUser(c)
	if !ok {
		return
	}
	periods, err := h.service.List(c.Request.Context(), user)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(200, gin.H{"res": periods})
}

// previewAway godoc
//
//	@Summary		Preview time away
//	@Description	Shows what would happen to each task if these people were away, without changing anything
//	@Tags			away
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Param			away	body		PreviewReq			true	"People, dates and choices"
//	@Success		200		{object}	map[string]Preview	"res: affected tasks and how many more the user cannot see"
//	@Failure		400		{object}	map[string]string	"error: Invalid dates or choice"
//	@Failure		401		{object}	map[string]string	"error: Authentication failed"
//	@Failure		403		{object}	map[string]string	"error: Not allowed to set time away for this person"
//	@Failure		404		{object}	map[string]string	"error: Time away not found"
//	@Failure		500		{object}	map[string]string	"error: Something went wrong"
//	@Router			/away/preview [post]
func (h *Handler) previewAway(c *gin.Context) {
	user, ok := currentUser(c)
	if !ok {
		return
	}
	var req PreviewReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "Invalid request: " + err.Error()})
		return
	}
	preview, err := h.service.Preview(c.Request.Context(), user, req)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(200, gin.H{"res": preview})
}

// createAway godoc
//
//	@Summary		Create time away
//	@Description	Creates one period per person, all or nothing. A period that has already begun takes effect at once
//	@Tags			away
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Param			away	body		CreateReq					true	"People, dates and choices"
//	@Success		201		{object}	map[string][]awModel.Period	"res: array of created time away"
//	@Failure		400		{object}	map[string]string			"error: Invalid dates or choice"
//	@Failure		401		{object}	map[string]string			"error: Authentication failed"
//	@Failure		403		{object}	map[string]string			"error: Not allowed to set time away for this person"
//	@Failure		409		{object}	map[string]string			"error: Somebody already has time away planned"
//	@Failure		500		{object}	map[string]string			"error: Something went wrong"
//	@Router			/away [post]
func (h *Handler) createAway(c *gin.Context) {
	user, ok := currentUser(c)
	if !ok {
		return
	}
	var req CreateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "Invalid request: " + err.Error()})
		return
	}
	periods, err := h.service.Create(c.Request.Context(), user, req)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(201, gin.H{"res": periods})
}

// updateAway godoc
//
//	@Summary		Update time away
//	@Description	Changes the dates and, when given, replaces the choices. The start of a period that has begun does not change
//	@Tags			away
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Param			id		path		int							true	"Away ID"
//	@Param			away	body		PeriodReq					true	"Dates and choices"
//	@Success		200		{object}	map[string]awModel.Period	"res: updated time away"
//	@Failure		400		{object}	map[string]string			"error: Invalid dates or choice"
//	@Failure		401		{object}	map[string]string			"error: Authentication failed"
//	@Failure		403		{object}	map[string]string			"error: Not allowed to set time away for this person"
//	@Failure		404		{object}	map[string]string			"error: Time away not found"
//	@Failure		500		{object}	map[string]string			"error: Something went wrong"
//	@Router			/away/{id} [put]
func (h *Handler) updateAway(c *gin.Context) {
	user, ok := currentUser(c)
	if !ok {
		return
	}
	id, ok := periodID(c)
	if !ok {
		return
	}
	var req PeriodReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "Invalid request: " + err.Error()})
		return
	}
	period, err := h.service.Update(c.Request.Context(), user, id, req)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(200, gin.H{"res": period})
}

// endAway godoc
//
//	@Summary		End time away
//	@Description	Brings somebody back now, or cancels time away that has not begun
//	@Tags			away
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Param			id	path		int						true	"Away ID"
//	@Success		200	{object}	map[string]interface{}	"res: id and status"
//	@Failure		400	{object}	map[string]string		"error: Invalid ID"
//	@Failure		401	{object}	map[string]string		"error: Authentication failed"
//	@Failure		403	{object}	map[string]string		"error: Not allowed to set time away for this person"
//	@Failure		404	{object}	map[string]string		"error: Time away not found"
//	@Failure		500	{object}	map[string]string		"error: Something went wrong"
//	@Router			/away/{id}/end [post]
func (h *Handler) endAway(c *gin.Context) {
	user, ok := currentUser(c)
	if !ok {
		return
	}
	id, ok := periodID(c)
	if !ok {
		return
	}
	if err := h.service.End(c.Request.Context(), user, id); err != nil {
		respondError(c, err)
		return
	}
	c.JSON(200, gin.H{"res": gin.H{"id": id, "status": awModel.StatusEnded}})
}

func Routes(router *gin.Engine, h *Handler, multiAuthMiddleware *auth.MultiAuthMiddleware) {
	routes := router.Group("api/v1/away")
	routes.Use(multiAuthMiddleware.MiddlewareFunc())
	h.register(routes)
}

func (h *Handler) register(routes *gin.RouterGroup) {
	routes.GET("", h.getAway)
	routes.POST("", h.createAway)
	routes.POST("/preview", h.previewAway)
	routes.PUT("/:id", h.updateAway)
	routes.POST("/:id/end", h.endAway)
}
