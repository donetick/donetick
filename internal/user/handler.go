package user

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"donetick.com/core/config"
	auth "donetick.com/core/internal/auth"
	"donetick.com/core/internal/auth/apple"
	cModel "donetick.com/core/internal/circle/model"
	cRepo "donetick.com/core/internal/circle/repo"
	"donetick.com/core/internal/email"
	"donetick.com/core/internal/mfa"
	nModel "donetick.com/core/internal/notifier/model"
	storage "donetick.com/core/internal/storage"
	storageRepo "donetick.com/core/internal/storage/repo"
	uModel "donetick.com/core/internal/user/model"
	uRepo "donetick.com/core/internal/user/repo"
	"donetick.com/core/internal/utils"
	"donetick.com/core/internal/webhook"
	"donetick.com/core/logging"
	jwt "github.com/appleboy/gin-jwt/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	limiter "github.com/ulule/limiter/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/oauth2/v1"
	"google.golang.org/api/option"
)

type Handler struct {
	userRepo               *uRepo.UserRepository
	circleRepo             *cRepo.CircleRepository
	jwtAuth                *jwt.GinJWTMiddleware
	tokenService           *auth.TokenService
	email                  email.Sender
	identityProvider       *auth.IdentityProvider
	isDonetickDotCom       bool
	IsUserCreationDisabled bool
	DonetickCloudConfig    config.DonetickCloudConfig
	storage                storage.Storage
	storageRepo            *storageRepo.StorageRepository
	signer                 storage.URLSigner
	deletionService        *DeletionService
	appleService           *apple.AppleService
	mfaService             *mfa.MFAService
	maxSubaccounts         int
	plusMaxSubaccounts     int
	oauth2Config           config.OAuth2Config
	singleCircleInstance   bool
	webhookPolicy          webhook.Policy
}

func NewHandler(ur *uRepo.UserRepository, cr *cRepo.CircleRepository,
	jwtAuth *jwt.GinJWTMiddleware, tokenService *auth.TokenService,
	email email.Sender,
	idp *auth.IdentityProvider, storage storage.Storage,
	signer storage.URLSigner, storageRepo *storageRepo.StorageRepository,
	appleService *apple.AppleService,
	deletionService *DeletionService, mfaService *mfa.MFAService, config *config.Config) *Handler {
	return &Handler{
		userRepo:               ur,
		circleRepo:             cr,
		jwtAuth:                jwtAuth,
		tokenService:           tokenService,
		email:                  email,
		identityProvider:       idp,
		isDonetickDotCom:       config.IsDoneTickDotCom,
		IsUserCreationDisabled: config.IsUserCreationDisabled,
		DonetickCloudConfig:    config.DonetickCloudConfig,
		storage:                storage,
		storageRepo:            storageRepo,
		signer:                 signer,
		deletionService:        deletionService,
		appleService:           appleService,
		mfaService:             mfaService,
		maxSubaccounts:         config.FeatureLimits.MaxSubaccounts,
		plusMaxSubaccounts:     config.FeatureLimits.PlusMaxSubaccounts,
		oauth2Config:           config.OAuth2Config,
		singleCircleInstance:   config.SingleCircleInstance,
		webhookPolicy:          webhook.PolicyFromConfig(config),
	}
}

// GetAllUsers godoc
//
//	@Summary		List circle users
//	@Description	Returns the users in the current user's circle, with signed profile image URLs.
//	@Tags			users
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Success		200	{object}	map[string][]uModel.User	"res: users"
//	@Failure		401	{object}	map[string]string			"error: User not authenticated"
//	@Failure		500	{object}	map[string]string			"error: Error getting users"
//	@Router			/api/v1/users/ [get]
func (h *Handler) GetAllUsers() gin.HandlerFunc {
	return func(c *gin.Context) {
		currentUser, ok := auth.CurrentUser(c)
		if !ok {
			c.JSON(http.StatusUnauthorized, gin.H{
				"error": "User not authenticated",
			})
			return
		}

		users, err := h.userRepo.GetAllUsers(c, currentUser.CircleID)
		if err != nil {
			c.JSON(500, gin.H{
				"error": "Error getting users",
			})
			return
		}

		for i := range users {
			users[i].Image = h.signer.SignIfLocal(users[i].Image)
		}

		c.JSON(200, gin.H{
			"res": users,
		})
	}
}

// signUp godoc
//
//	@Summary		Sign up
//	@Description	Creates a user with their own circle. Returns 403 when user creation or password auth is disabled on the instance.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			request	body		user.signUp.SignUpReq	true	"New account"
//	@Success		201		{object}	map[string]string		"empty object"
//	@Failure		400		{object}	map[string]string		"error: Invalid request | Username can only contain lowercase letters (a-z), numbers (0-9), dots (.), and hyphens (-)"
//	@Failure		403		{object}	map[string]string		"error: User creation is disabled | Password authentication is disabled on this instance"
//	@Failure		500		{object}	map[string]string		"error: Error creating user, email already exists or username is taken"
//	@Router			/api/v1/auth/ [post]
func (h *Handler) signUp(c *gin.Context) {
	if h.IsUserCreationDisabled {
		c.JSON(403, gin.H{
			"error": "User creation is disabled",
		})
		return
	}

	type SignUpReq struct {
		Username    string `json:"username" binding:"required,min=4,max=20"`
		Password    string `json:"password" binding:"required,min=8,max=64"`
		Email       string `json:"email" binding:"required,email"`
		DisplayName string `json:"displayName"`
		// Timezone is the client's IANA zone (e.g. "America/New_York"), sent at
		// signup so time-of-day features -- digest notifications above all --
		// work from the first day. Optional: older clients omit it and the user
		// stays on the UTC fallback until they save a timezone in settings.
		Timezone string `json:"timezone"`
	}
	var signupReq SignUpReq
	if err := c.BindJSON(&signupReq); err != nil {
		c.JSON(400, gin.H{
			"error": "Invalid request",
		})
		return
	}
	if signupReq.DisplayName == "" {
		signupReq.DisplayName = signupReq.Username
	}

	// A bad timezone isn't worth failing a signup over -- drop it and let the
	// user correct it in settings, same as a client that never sent one.
	if signupReq.Timezone != "" && !utils.IsValidTimezone(signupReq.Timezone) {
		logging.FromContext(c).Warn("signup: ignoring invalid timezone",
			"timezone", signupReq.Timezone, "username", signupReq.Username)
		signupReq.Timezone = ""
	}

	// Validate username format
	if !utils.IsValidUsername(signupReq.Username) {
		c.JSON(400, gin.H{
			"error": "Username can only contain lowercase letters (a-z), numbers (0-9), dots (.), and hyphens (-)",
		})
		return
	}

	password, err := auth.EncodePassword(signupReq.Password)
	signupReq.Username = html.EscapeString(signupReq.Username)
	signupReq.DisplayName = html.EscapeString(signupReq.DisplayName)

	if err != nil {
		c.JSON(500, gin.H{
			"error": "Error encoding password",
		})
		return
	}
	var insertedUser *uModel.User
	if insertedUser, err = h.userRepo.CreateUser(c, &uModel.User{
		Username:    signupReq.Username,
		Password:    password,
		DisplayName: signupReq.DisplayName,
		Email:       signupReq.Email,
		Timezone:    signupReq.Timezone,
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}); err != nil {
		c.JSON(500, gin.H{
			"error": "Error creating user, email already exists or username is taken",
		})
		return
	}
	var userCircle *cModel.Circle
	role := cModel.UserRoleAdmin
	if h.singleCircleInstance {
		// In single-circle mode, every signup joins the shared household circle
		// (ID 1) instead of getting its own. The first signup bootstraps it.
		userCircle, err = h.circleRepo.GetCircleByID(c, 1)
		if err != nil {
			userCircle, err = h.circleRepo.CreateCircle(c, &cModel.Circle{
				Name:       "Home",
				CreatedAt:  time.Now().UTC(),
				UpdatedAt:  time.Now().UTC(),
				InviteCode: utils.GenerateInviteCode(c),
			})
		} else {
			role = cModel.UserRoleMember
		}
	} else {
		userCircle, err = h.circleRepo.CreateCircle(c, &cModel.Circle{
			Name:       signupReq.DisplayName + "'s circle",
			CreatedAt:  time.Now().UTC(),
			UpdatedAt:  time.Now().UTC(),
			InviteCode: utils.GenerateInviteCode(c),
		})
	}

	if err != nil {
		c.JSON(500, gin.H{
			"error": "Error creating circle",
		})
		return
	}

	if err := h.circleRepo.AddUserToCircle(c, &cModel.UserCircle{
		UserID:    insertedUser.ID,
		CircleID:  userCircle.ID,
		Role:      role,
		IsActive:  true,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		c.JSON(500, gin.H{
			"error": "Error adding user to circle",
		})
		return
	}
	insertedUser.CircleID = userCircle.ID
	if err := h.userRepo.UpdateUser(c, insertedUser); err != nil {
		c.JSON(500, gin.H{
			"error": "Error updating user",
		})
		return
	}
	if err := h.storageRepo.CreateStorageUsage(c, insertedUser.ID, userCircle.ID); err != nil {
		c.JSON(500, gin.H{
			"error": "Error initializing storage",
		})
		return
	}

	c.JSON(201, gin.H{})
}

// GetUserProfile godoc
//
//	@Summary	Get my profile
//	@Tags		users
//	@Produce	json
//	@Security	JWTKeyAuth
//	@Security	APIKeyAuth
//	@Success	200	{object}	map[string]uModel.UserDetails	"res: current user"
//	@Failure	401	{object}	map[string]string				"error: User not authenticated"
//	@Router		/api/v1/users/profile [get]
func (h *Handler) GetUserProfile(c *gin.Context) {
	user, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{
			"error": "User not authenticated",
		})
		return
	}
	user.Image = h.signer.SignIfLocal(user.Image)
	c.JSON(200, gin.H{
		"res": user,
	})
}

func (h *Handler) syncOIDCRole(c *gin.Context, userID, circleID int, groups []string) {
	logger := logging.FromContext(c)
	resolvedRole, active := auth.ResolveRoleFromGroups(groups, h.oauth2Config.AdminGroups, h.oauth2Config.ManagerGroups)
	if !active {
		return
	}

	currentRole, err := h.circleRepo.GetUserCircleRole(c, circleID, userID)
	if err != nil {
		logger.Warnw("OIDC role sync: failed to get current role", "userID", userID, "circleID", circleID, "err", err)
		return
	}

	if currentRole == cModel.Role(resolvedRole) {
		return
	}

	if err := h.circleRepo.ChangeUserRole(c, circleID, userID, resolvedRole); err != nil {
		logger.Errorw("OIDC role sync: failed to update role", "userID", userID, "circleID", circleID, "resolvedRole", resolvedRole, "err", err)
		return
	}
	logger.Infow("OIDC role sync", "userID", userID, "circleID", circleID, "oldRole", currentRole, "newRole", resolvedRole, "groups", groups)
}

// thirdPartyAuthCallback godoc
//
//	@Summary		Sign in with a third-party provider
//	@Description	Exchanges a provider credential for Donetick tokens, creating the account on first sign-in. The body depends on provider: google sends {token, provider}; apple sends {provider, data{provider, result{idToken, ...}}}; oauth2 sends {code, redirect_uri, verifier}. Users with MFA get {mfaRequired: true, sessionToken} instead of tokens; finish with POST /api/v1/auth/mfa/verify.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			provider	path		string					true	"Identity provider"	Enums(google, apple, oauth2)
//	@Param			request		body		map[string]interface{}	true	"Provider credential (see description)"
//	@Success		200			{object}	auth.TokenResponse		"tokens (or mfaRequired + sessionToken)"
//	@Failure		400			{object}	map[string]string		"error: Invalid request | Invalid token | Invalid Apple ID token | Authorization code is required"
//	@Failure		500			{object}	map[string]string		"error: Authentication failed | Unable to create user | Unable to Generate a Token"
//	@Router			/api/v1/auth/{provider}/callback [post]
func (h *Handler) thirdPartyAuthCallback(c *gin.Context) {

	// read :provider from path param, if param is google check the token with google if it's valid and fetch the user details:
	logger := logging.FromContext(c)
	provider := c.Param("provider")
	logger.Infow("account.handler.thirdPartyAuthCallback", "provider", provider)

	switch provider {
	case "google":
		c.Set("auth_provider", "3rdPartyAuth")
		type OAuthRequest struct {
			Token    string `json:"token" binding:"required"`
			Provider string `json:"provider" binding:"required"`
		}
		var body OAuthRequest
		if err := c.ShouldBindJSON(&body); err != nil {
			logger.Errorw("account.handler.thirdPartyAuthCallback failed to bind", "err", err)
			c.JSON(http.StatusBadRequest, gin.H{
				"error": "Invalid request: " + err.Error(),
			})
			return
		}

		// logger.Infow("account.handler.thirdPartyAuthCallback", "token", token)
		service, err := oauth2.NewService(c, option.WithHTTPClient(http.DefaultClient))
		if err != nil {
			logger.Errorw("account.handler.thirdPartyAuthCallback failed to create oauth2 service", "err", err)
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": "Authentication service unavailable",
			})
			return
		}

		tokenInfo, err := service.Tokeninfo().AccessToken(body.Token).Do()
		if err != nil {
			logger.Errorw("account.handler.thirdPartyAuthCallback failed to get token info", "err", err)
			c.JSON(http.StatusBadRequest, gin.H{
				"error": "Invalid token",
			})
			return
		}
		logger.Infow("account.handler.thirdPartyAuthCallback", "tokenInfo", tokenInfo)
		if tokenInfo.Audience != h.DonetickCloudConfig.GoogleClientID && tokenInfo.Audience != h.DonetickCloudConfig.GoogleIOSClientID && tokenInfo.Audience != h.DonetickCloudConfig.GoogleAndroidClientID {
			logger.Errorw("account.handler.thirdPartyAuthCallback token audience mismatch", "audience", tokenInfo.Audience)
			c.JSON(http.StatusBadRequest, gin.H{
				"error": "Invalid token",
			})
			return
		}
		userinfo, err := service.Userinfo.Get().Do(googleapi.QueryParameter("access_token", body.Token))
		logger.Infow("account.handler.thirdPartyAuthCallback", "tokenInfo", userinfo)
		if err != nil {
			logger.Errorw("account.handler.thirdPartyAuthCallback failed to get token info", "err", err)
			c.JSON(http.StatusBadRequest, gin.H{
				"error": "Invalid token",
			})
			return
		}

		acc, err := h.userRepo.FindByEmail(c, userinfo.Email)

		if err != nil {
			// create a random password for the user using crypto/rand:
			password := auth.GenerateRandomPassword(12)
			encodedPassword, err := auth.EncodePassword(password) //nolint:ineffassign
			if err != nil {
				logger.Errorw("account.handler.thirdPartyAuthCallback failed to encode password", "err", err)
				c.JSON(http.StatusInternalServerError, gin.H{
					"error": "Unable to create user account",
				})
				return
			}
			account := &uModel.User{
				Username:    userinfo.Id,
				Email:       userinfo.Email,
				Image:       userinfo.Picture,
				Password:    encodedPassword,
				DisplayName: userinfo.GivenName,
				Provider:    uModel.AuthProviderGoogle,
			}
			createdUser, err := h.userRepo.CreateUser(c, account)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{
					"error": "Unable to create user",
				})
				return

			}
			// Create Circle for the user:
			userCircle, err := h.circleRepo.CreateCircle(c, &cModel.Circle{
				Name:       userinfo.GivenName + "'s circle",
				CreatedAt:  time.Now().UTC(),
				UpdatedAt:  time.Now().UTC(),
				InviteCode: utils.GenerateInviteCode(c),
			})

			if err != nil {
				c.JSON(500, gin.H{
					"error": "Error creating circle",
				})
				return
			}

			if err := h.circleRepo.AddUserToCircle(c, &cModel.UserCircle{
				UserID:    createdUser.ID,
				CircleID:  userCircle.ID,
				Role:      "admin",
				IsActive:  true,
				CreatedAt: time.Now().UTC(),
				UpdatedAt: time.Now().UTC(),
			}); err != nil {
				c.JSON(500, gin.H{
					"error": "Error adding user to circle",
				})
				return
			}
			createdUser.CircleID = userCircle.ID
			if err := h.userRepo.UpdateUser(c, createdUser); err != nil {
				c.JSON(500, gin.H{
					"error": "Error updating user",
				})
				return
			}
			if err := h.storageRepo.CreateStorageUsage(c, createdUser.ID, userCircle.ID); err != nil {
				c.JSON(500, gin.H{
					"error": "Error initializing storage",
				})
				return
			}
		}
		// Check if user has MFA enabled
		if acc.MFAEnabled {
			// Create MFA session for third-party auth
			sessionToken, err := h.mfaService.GenerateSessionToken()
			if err != nil {
				logger.Errorw("Failed to generate MFA session token", "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Authentication failed"})
				return
			}

			mfaSession := &uModel.MFASession{
				SessionToken: sessionToken,
				UserID:       acc.ID,
				AuthMethod:   "google",
				Verified:     false,
				CreatedAt:    time.Now().UTC(),
				ExpiresAt:    time.Now().UTC().Add(10 * time.Minute),
				UserData:     acc.Username,
			}

			if err := h.userRepo.CreateMFASession(c, mfaSession); err != nil {
				logger.Errorw("Failed to create MFA session", "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Authentication failed"})
				return
			}

			c.JSON(http.StatusOK, gin.H{
				"mfaRequired":  true,
				"sessionToken": sessionToken,
			})
			return
		}
		// Generate tokens including refresh token:
		tokenResponse, err := h.tokenService.GenerateTokens(c.Request.Context(), acc)
		if err != nil {
			logger.Errorw("Unable to generate tokens", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": "Unable to Generate a Token",
			})
			return
		}
		c.SetCookie("refresh_token", tokenResponse.RefreshToken, int(h.tokenService.RefreshTokenExpiry().Seconds()), "/", "", true, true)
		c.JSON(http.StatusOK, tokenResponse)
		return
	case "apple":
		c.Set("auth_provider", "3rdPartyAuth")
		// AppleAuthRequest matches the structure of the incoming Apple auth payload
		type AppleAuthRequest struct {
			Provider string `json:"provider" binding:"required"`
			Data     struct {
				Provider string `json:"provider"`
				Result   struct {
					IDToken     string `json:"idToken"`
					AccessToken struct {
						Token string `json:"token"`
					} `json:"accessToken"`
					Profile struct {
						User       string `json:"user"`
						GivenName  string `json:"givenName"`
						FamilyName string `json:"familyName"`
						Email      string `json:"email"`
					} `json:"profile"`
				} `json:"result"`
			} `json:"data"`
		}

		var body AppleAuthRequest
		if err := c.ShouldBindJSON(&body); err != nil {
			logger.Errorw("account.handler.thirdPartyAuthCallback (apple) failed to bind", "err", err)
			c.JSON(http.StatusBadRequest, gin.H{
				"error": "Invalid request: " + err.Error(),
			})
			return
		}

		// Validate the ID token - use the JWT from accessToken.token, not the short idToken
		idToken := body.Data.Result.IDToken
		if idToken == "" || len(idToken) < 100 { // JWT tokens are much longer
			// Fallback to accessToken.token which contains the actual JWT
			idToken = body.Data.Result.AccessToken.Token
		}
		userInfo, err := h.appleService.ValidateIDToken(c.Request.Context(), idToken)
		if err != nil {
			logger.Errorw("account.handler.thirdPartyAuthCallback (apple) failed to validate token", "err", err)
			c.JSON(http.StatusBadRequest, gin.H{
				"error": "Invalid Apple ID token",
			})
			return
		}

		logger.Infow("account.handler.thirdPartyAuthCallback (apple)", "userInfo", userInfo)

		// Check if user exists
		acc, err := h.userRepo.FindByEmail(c, userInfo.Email)

		if err != nil {
			// Create user account
			password := auth.GenerateRandomPassword(12)
			encodedPassword, err := auth.EncodePassword(password)
			if err != nil {
				logger.Errorw("account.handler.thirdPartyAuthCallback (apple) failed to encode password", "err", err)
				c.JSON(http.StatusInternalServerError, gin.H{
					"error": "Unable to create user account",
				})
				return
			}

			// Use provided names from profile or fallback to email
			displayName := body.Data.Result.Profile.GivenName
			if displayName == "" {
				displayName = userInfo.Email
			}

			account := &uModel.User{
				Username:    userInfo.Sub,
				Email:       userInfo.Email,
				Password:    encodedPassword,
				DisplayName: displayName,
				Provider:    uModel.AuthProviderApple,
			}

			createdUser, err := h.userRepo.CreateUser(c, account)
			if err != nil {
				logger.Errorw("account.handler.thirdPartyAuthCallback (apple) failed to create user", "err", err)
				c.JSON(http.StatusInternalServerError, gin.H{
					"error": "Unable to create user",
				})
				return
			}

			// Create Circle for the user
			userCircle, err := h.circleRepo.CreateCircle(c, &cModel.Circle{
				Name:       displayName + "'s circle",
				CreatedAt:  time.Now().UTC(),
				UpdatedAt:  time.Now().UTC(),
				InviteCode: utils.GenerateInviteCode(c),
			})

			if err != nil {
				logger.Errorw("account.handler.thirdPartyAuthCallback (apple) failed to create circle", "err", err)
				c.JSON(500, gin.H{
					"error": "Error creating circle",
				})
				return
			}

			if err := h.circleRepo.AddUserToCircle(c, &cModel.UserCircle{
				UserID:    createdUser.ID,
				CircleID:  userCircle.ID,
				Role:      "admin",
				IsActive:  true,
				CreatedAt: time.Now().UTC(),
				UpdatedAt: time.Now().UTC(),
			}); err != nil {
				logger.Errorw("account.handler.thirdPartyAuthCallback (apple) failed to add user to circle", "err", err)
				c.JSON(500, gin.H{
					"error": "Error adding user to circle",
				})
				return
			}

			createdUser.CircleID = userCircle.ID
			if err := h.userRepo.UpdateUser(c, createdUser); err != nil {
				logger.Errorw("account.handler.thirdPartyAuthCallback (apple) failed to update user", "err", err)
				c.JSON(500, gin.H{
					"error": "Error updating user",
				})
				return
			}
			if err := h.storageRepo.CreateStorageUsage(c, createdUser.ID, userCircle.ID); err != nil {
				logger.Errorw("account.handler.thirdPartyAuthCallback (apple) failed to create storage usage", "err", err)
				c.JSON(500, gin.H{
					"error": "Error initializing storage",
				})
				return
			}

			acc = &uModel.UserDetails{User: *createdUser}
		}

		// Check if user has MFA enabled
		if acc.MFAEnabled {
			// Create MFA session for Apple auth
			sessionToken, err := h.mfaService.GenerateSessionToken()
			if err != nil {
				logger.Errorw("Failed to generate MFA session token", "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Authentication failed"})
				return
			}

			mfaSession := &uModel.MFASession{
				SessionToken: sessionToken,
				UserID:       acc.ID,
				AuthMethod:   "apple",
				Verified:     false,
				CreatedAt:    time.Now().UTC(),
				ExpiresAt:    time.Now().UTC().Add(10 * time.Minute),
				UserData:     acc.Username,
			}

			if err := h.userRepo.CreateMFASession(c, mfaSession); err != nil {
				logger.Errorw("Failed to create MFA session", "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Authentication failed"})
				return
			}

			c.JSON(http.StatusOK, gin.H{
				"mfaRequired":  true,
				"sessionToken": sessionToken,
			})
			return
		}

		// Generate tokens including refresh token:
		tokenResponse, err := h.tokenService.GenerateTokens(c.Request.Context(), acc)
		if err != nil {
			logger.Errorw("Unable to generate tokens for Apple user", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": "Unable to Generate a Token",
			})
			return
		}
		c.SetCookie("refresh_token", tokenResponse.RefreshToken, int(h.tokenService.RefreshTokenExpiry().Seconds()), "/", "", true, true)
		c.JSON(http.StatusOK, tokenResponse)
		return
	case "oauth2":
		c.Set("auth_provider", "3rdPartyAuth")
		// Read the ID token from the request bod
		type Request struct {
			Code        string `json:"code"`
			RedirectURI string `json:"redirect_uri"`
			Verifier    string `json:"verifier"`
		}
		var req Request
		if err := c.ShouldBindJSON(&req); err != nil {
			logger.Errorw("account.handler.thirdPartyAuthCallback (oauth2) failed to bind request", "err", err)
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request: " + err.Error()})
			return
		}

		// Validate that the code is not empty
		if req.Code == "" {
			logger.Errorw("account.handler.thirdPartyAuthCallback (oauth2) empty authorization code")
			c.JSON(http.StatusBadRequest, gin.H{"error": "Authorization code is required"})
			return
		}

		logger.Infow("account.handler.thirdPartyAuthCallback (oauth2) attempting to exchange code", "codeLength", len(req.Code), "redirectURI", req.RedirectURI)

		// Pass the redirect URI from the request if provided, otherwise use config default
		token, err := h.identityProvider.ExchangeToken(c, req.Code, req.RedirectURI, req.Verifier)

		if err != nil {
			logger.Errorw("account.handler.thirdPartyAuthCallback (oauth2) failed to exchange token", "err", err, "code", req.Code[:min(len(req.Code), 10)]+"...")
			// Return a more specific error message based on the OAuth2 error
			if strings.Contains(err.Error(), "invalid_grant") {
				c.JSON(http.StatusBadRequest, gin.H{
					"error": "Authorization code is invalid, expired, or already used. Please try the authentication process again.",
				})
			} else {
				c.JSON(http.StatusInternalServerError, gin.H{
					"error": "Failed to exchange authorization code for token",
				})
			}
			return
		}

		claims, err := h.identityProvider.GetUserInfo(c, token)
		if err != nil {
			logger.Error("account.handler.thirdPartyAuthCallback (oauth2) failed to get claims", "err", err)
		}

		acc, err := h.userRepo.FindByEmail(c, claims.Email)
		if err != nil {
			// Create user
			password := auth.GenerateRandomPassword(12)
			encodedPassword, err := auth.EncodePassword(password)
			if err != nil {
				logger.Error("account.handler.thirdPartyAuthCallback (oauth2) password encoding failed", "err", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Password encoding failed"})
				return
			}
			// Prefer the OIDC `preferred_username` claim for the username;
			// fall back to email so the unique column stays non-empty when
			// the provider doesn't supply one.
			username := claims.Username
			if username == "" {
				username = claims.Email
			}
			account := &uModel.User{
				Username:    username,
				Email:       claims.Email,
				Password:    encodedPassword,
				Image:       claims.Picture,
				DisplayName: claims.DisplayName,
				Provider:    uModel.AuthProviderOAuth2,
			}
			createdUser, err := h.userRepo.CreateUser(c, account)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{
					"error": "Unable to create user",
				})
				return

			}
			var circleID int
			if h.singleCircleInstance {
				// In single-circle mode, add user to the shared household circle (ID 1).
				// Create it if it doesn't exist yet (first user bootstraps the circle).
				sharedCircle, err := h.circleRepo.GetCircleByID(c, 1)
				if err != nil {
					sharedCircle, err = h.circleRepo.CreateCircle(c, &cModel.Circle{
						Name:       "Home",
						CreatedAt:  time.Now().UTC(),
						UpdatedAt:  time.Now().UTC(),
						InviteCode: utils.GenerateInviteCode(c),
					})
					if err != nil {
						c.JSON(500, gin.H{"error": "Error creating shared circle"})
						return
					}
				}
				circleID = sharedCircle.ID

				// Resolve role from OIDC groups; default to member if no match or no config.
				role := cModel.UserRole(cModel.RoleMember)
				if resolvedRole, active := auth.ResolveRoleFromGroups(claims.Groups, h.oauth2Config.AdminGroups, h.oauth2Config.ManagerGroups); active {
					role = cModel.UserRole(resolvedRole)
				}

				if err := h.circleRepo.AddUserToCircle(c, &cModel.UserCircle{
					UserID:    createdUser.ID,
					CircleID:  circleID,
					Role:      role,
					IsActive:  true,
					CreatedAt: time.Now().UTC(),
					UpdatedAt: time.Now().UTC(),
				}); err != nil {
					c.JSON(500, gin.H{"error": "Error adding user to circle"})
					return
				}
			} else {
				// Default: create a personal circle for the new user.
				userCircle, err := h.circleRepo.CreateCircle(c, &cModel.Circle{
					Name:       claims.DisplayName + "'s circle",
					CreatedAt:  time.Now().UTC(),
					UpdatedAt:  time.Now().UTC(),
					InviteCode: utils.GenerateInviteCode(c),
				})
				if err != nil {
					c.JSON(500, gin.H{"error": "Error creating circle"})
					return
				}
				circleID = userCircle.ID

				if err := h.circleRepo.AddUserToCircle(c, &cModel.UserCircle{
					UserID:    createdUser.ID,
					CircleID:  circleID,
					Role:      "admin",
					IsActive:  true,
					CreatedAt: time.Now().UTC(),
					UpdatedAt: time.Now().UTC(),
				}); err != nil {
					c.JSON(500, gin.H{"error": "Error adding user to circle"})
					return
				}

				// Sync role from OIDC groups if configured (may demote from admin).
				h.syncOIDCRole(c, createdUser.ID, circleID, claims.Groups)
			}

			createdUser.CircleID = circleID
			if err := h.userRepo.UpdateUser(c, createdUser); err != nil {
				c.JSON(500, gin.H{
					"error": "Error updating user",
				})
				return
			}
			if err := h.storageRepo.CreateStorageUsage(c, createdUser.ID, circleID); err != nil {
				c.JSON(500, gin.H{
					"error": "Error initializing storage",
				})
				return
			}
			acc = &uModel.UserDetails{User: *createdUser}
		}
		// Check if user has MFA enabled
		if acc.MFAEnabled {
			// Create MFA session for OAuth2 auth
			sessionToken, err := h.mfaService.GenerateSessionToken()
			if err != nil {
				logger.Error("Failed to generate MFA session token", "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Authentication failed"})
				return
			}

			mfaSession := &uModel.MFASession{
				SessionToken: sessionToken,
				UserID:       acc.ID,
				AuthMethod:   "oauth2",
				Verified:     false,
				CreatedAt:    time.Now().UTC(),
				ExpiresAt:    time.Now().UTC().Add(10 * time.Minute),
				UserData:     acc.Username,
			}

			if err := h.userRepo.CreateMFASession(c, mfaSession); err != nil {
				logger.Error("Failed to create MFA session", "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Authentication failed"})
				return
			}

			c.JSON(http.StatusOK, gin.H{
				"mfaRequired":  true,
				"sessionToken": sessionToken,
			})
			return
		}
		// Set profile image from OAuth provider if not already set
		if acc.Image == "" && claims.Picture != "" {
			err := h.userRepo.UpdateUserImage(c, acc.ID, claims.Picture)
			if err != nil {
				logger.Warn("Failed to update profile image", "userID", acc.ID, "err", err)
			}
		}
		// Sync role from OIDC groups on every login (IdP is source of truth).
		h.syncOIDCRole(c, acc.ID, acc.CircleID, claims.Groups)
		// Generate tokens including refresh token:
		tokenResponse, err := h.tokenService.GenerateTokens(c.Request.Context(), acc)
		if err != nil {
			logger.Errorw("Unable to generate tokens", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": "Unable to Generate a Token",
			})
			return
		}
		c.SetCookie("refresh_token", tokenResponse.RefreshToken, int(h.tokenService.RefreshTokenExpiry().Seconds()), "/", "", true, true)
		c.JSON(http.StatusOK, tokenResponse)
		return
	}
}

// resetPassword godoc
//
//	@Summary		Request a password reset
//	@Description	Emails a password reset link. Unknown emails also get 200, so accounts cannot be discovered.
//	@Tags			auth
//	@Accept			json
//	@Produce		json
//	@Param			request	body		user.resetPassword.ResetPasswordReq	true	"Account email"
//	@Success		200		{object}	map[string]string					"empty object"
//	@Failure		400		{object}	map[string]string					"error: Invalid request | User account created with google login. Please login with google"
//	@Failure		403		{object}	map[string]string					"error: Password authentication is disabled on this instance"
//	@Failure		500		{object}	map[string]string					"error: Unable to generate token | Unable to send email"
//	@Router			/api/v1/auth/reset [post]
func (h *Handler) resetPassword(c *gin.Context) {
	log := logging.FromContext(c)
	type ResetPasswordReq struct {
		Email string `json:"email" binding:"required,email"`
	}
	var req ResetPasswordReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "Invalid request: " + err.Error(),
		})
		return
	}
	user, err := h.userRepo.FindByEmail(c, req.Email)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{})
		log.Error("account.handler.resetPassword failed to find user")
		return
	}
	if user.Provider != 0 {
		// user create account thought login with Gmail. they can reset the password they just need to login with google again
		c.JSON(
			http.StatusForbidden,
			gin.H{
				"error": "User account created with google login. Please login with google",
			},
		)
		return
	}
	// generate a random password:
	token, err := auth.GenerateEmailResetToken(c)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "Unable to generate token",
		})
		return
	}

	err = h.userRepo.SetPasswordResetToken(c, req.Email, token)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "Unable to generate password",
		})
		return
	}
	// send an email to the user with the new password:
	err = h.email.SendResetPasswordEmail(c, req.Email, token)
	if err != nil {
		log.Errorw("account.handler.resetPassword failed to send email", "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "Unable to send email",
		})
		return
	}

	// send an email to the user with the new password:
	c.JSON(http.StatusOK, gin.H{})
}

// updateUserPassword godoc
//
//	@Summary	Set a new password from a reset link
//	@Tags		auth
//	@Accept		json
//	@Produce	json
//	@Param		c		query		string								true	"Reset code from the email link"
//	@Param		request	body		user.updateUserPassword.RequestBody	true	"New password"
//	@Success	200		{object}	map[string]string					"empty object"
//	@Failure	400		{object}	map[string]string					"error: Invalid code | Invalid request"
//	@Failure	403		{object}	map[string]string					"error: Password authentication is disabled on this instance"
//	@Failure	500		{object}	map[string]string					"error: Unable to process password | Unable to reset password"
//	@Router		/api/v1/auth/password [post]
func (h *Handler) updateUserPassword(c *gin.Context) {
	logger := logging.FromContext(c)
	// read the code from query param:
	code := c.Query("c")
	email, code, err := email.DecodeEmailAndCode(code)
	if err != nil {
		logger.Errorw("account.handler.verify failed to decode email and code", "err", err)
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "Invalid code",
		})
		return

	}
	// read password from body:
	type RequestBody struct {
		Password string `json:"password" binding:"required,min=8,max=64"`
	}
	var body RequestBody
	if err := c.ShouldBindJSON(&body); err != nil {
		logger.Errorw("user.handler.resetAccountPassword failed to bind", "err", err)
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "Invalid request: " + err.Error(),
		})
		return

	}
	password, err := auth.EncodePassword(body.Password)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "Unable to process password",
		})
		return
	}

	err = h.userRepo.UpdatePasswordByToken(c.Request.Context(), email, code, password)
	if err != nil {
		logger.Errorw("account.handler.resetAccountPassword failed to reset password", "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "Unable to reset password",
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{})

}

// validateUserImage constrains what a client may store in User.Image. The
// field is later fed to storage.Delete by updateProfilePhoto, so an arbitrary
// string here is a path-traversal primitive: a value like
// "x/profiles/../users/<other id>/<uuid>.ext" is re-sliced at "profiles/" and
// cleaned into another user's private upload key.
//
// Only two shapes are legitimate: an absolute http(s) URL (an OIDC picture
// claim or a public-bucket URL), or the caller's own profiles/<id>/ storage
// key. A signed key may round-trip back from GET /users with its signature
// query attached, so that is stripped rather than rejected.
func validateUserImage(image string, userID int) (string, error) {
	if image == "" {
		return "", nil
	}
	if strings.HasPrefix(image, "http://") || strings.HasPrefix(image, "https://") {
		if _, err := url.ParseRequestURI(image); err != nil {
			return "", errors.New("Invalid image URL")
		}
		return image, nil
	}

	key := image
	if idx := strings.IndexAny(key, "?#"); idx >= 0 {
		key = key[:idx]
	}
	key = path.Clean(key)
	// Legacy rows stored the storage base directory in the path
	// (e.g. "uploads/profiles/2/uuid.jpg"); normalize to the relative key so
	// a client echoing one back is not rejected. Cleaning first is what makes
	// this safe — a traversal segment can no longer survive the re-slice.
	if idx := strings.Index(key, "profiles/"); idx > 0 {
		key = key[idx:]
	}
	if !strings.HasPrefix(key, fmt.Sprintf("profiles/%d/", userID)) {
		return "", errors.New("Invalid image: must be an http(s) URL or your own profile photo path")
	}
	return key, nil
}

// UpdateUserDetails godoc
//
//	@Summary		Update my profile
//	@Description	Updates display name, Telegram chat ID, profile image and timezone. Omitted fields are left unchanged.
//	@Tags			users
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			request	body		user.UpdateUserDetails.UpdateUserReq	true	"Fields to change"
//	@Success		200		{object}	uModel.UserDetails						"updated user"
//	@Failure		400		{object}	map[string]string						"error: Invalid request | Invalid timezone | Invalid image"
//	@Failure		401		{object}	map[string]string						"error: User not authenticated"
//	@Failure		500		{object}	map[string]string						"error: Error updating user"
//	@Router			/api/v1/users [put]
func (h *Handler) UpdateUserDetails(c *gin.Context) {
	type UpdateUserReq struct {
		DisplayName *string `json:"displayName" binding:"omitempty"`
		ChatID      *int64  `json:"chatID" binding:"omitempty"`
		Image       *string `json:"image" binding:"omitempty"`
		Timezone    *string `json:"timezone" binding:"omitempty"`
	}
	user, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{
			"error": "User not authenticated",
		})
		return
	}
	var req UpdateUserReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{
			"error": "Invalid request: " + err.Error(),
		})
		return
	}
	// update non-nil fields:
	if req.DisplayName != nil {
		user.DisplayName = html.EscapeString(*req.DisplayName)
	}
	if req.ChatID != nil {
		user.ChatID = *req.ChatID
	}
	if req.Image != nil {
		img, err := validateUserImage(*req.Image, user.ID)
		if err != nil {
			c.JSON(400, gin.H{
				"error": err.Error(),
			})
			return
		}
		user.Image = img
	}
	if req.Timezone != nil {
		if !utils.IsValidTimezone(*req.Timezone) {
			c.JSON(400, gin.H{
				"error": "Invalid timezone",
			})
			return
		}
		user.Timezone = *req.Timezone
	}

	if err := h.userRepo.UpdateUser(c, &user.User); err != nil {
		c.JSON(500, gin.H{
			"error": "Error updating user",
		})
		return
	}
	c.JSON(200, user)
}

// CreateLongLivedToken godoc
//
//	@Summary		Create an API token
//	@Description	Creates a long-lived API token for the secretkey header. The full token is only returned here. Users with MFA must include a valid mfaCode.
//	@Tags			users
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			request	body		user.CreateLongLivedToken.TokenRequest	true	"Token name and optional MFA code"
//	@Success		200		{object}	map[string]interface{}					"res: {id, name, userId, token, prefix, createdAt}, message (optional)"
//	@Failure		400		{object}	map[string]string						"error: Invalid request | Invalid MFA code"
//	@Failure		401		{object}	map[string]string						"error: User not authenticated"
//	@Failure		500		{object}	map[string]string						"error: Failed to store the token"
//	@Router			/api/v1/users/tokens [post]
func (h *Handler) CreateLongLivedToken(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	type TokenRequest struct {
		Name      string     `json:"name" binding:"required,max=100"`
		Scopes    []string   `json:"scopes" binding:"required"`
		ExpiresAt *time.Time `json:"expiresAt" binding:"required"`
		CircleID  *int       `json:"circleId"`
		MFACode   string     `json:"mfaCode"` // Optional MFA code for enhanced security
	}
	var req TokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request: " + err.Error()})
		return
	}

	if !auth.ValidAPITokenScopes(req.Scopes) || req.ExpiresAt == nil || !req.ExpiresAt.After(time.Now().UTC()) || (req.CircleID != nil && *req.CircleID != currentUser.CircleID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Explicit valid scopes, a future expiresAt, and an accessible circleId are required"})
		return
	}
	if currentUser.MFAEnabled && req.MFACode == "" {
		c.JSON(http.StatusForbidden, gin.H{"error": "MFA code required"})
		return
	}
	// Verify step-up MFA when enabled.
	if currentUser.MFAEnabled && req.MFACode != "" {
		valid, newUsedCodes, err := h.mfaService.IsCodeValid(
			currentUser.MFASecret,
			currentUser.MFABackupCodes,
			currentUser.MFARecoveryUsed,
			req.MFACode,
		)

		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to validate MFA code"})
			return
		}

		if !valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid MFA code"})
			return
		}

		// Update used codes if a backup code was used
		if newUsedCodes != currentUser.MFARecoveryUsed {
			if err := h.userRepo.UpdateMFARecoveryCodes(c, currentUser.ID, newUsedCodes); err != nil {
				logging.FromContext(c).Errorw("Failed to update recovery codes", "error", err)
				c.AbortWithStatus(http.StatusInternalServerError)
				return
			}
		}
	}

	// Step 1: Generate a secure random number
	randomBytes := make([]byte, 32) // 256-bit random secret
	_, err := rand.Read(randomBytes)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate random part of the token"})
		return
	}

	tokenBody := hex.EncodeToString(randomBytes)

	tokenModel, err := h.userRepo.StoreAPIToken(c, currentUser.ID, req.Name, tokenBody, uModel.APITokenPrefix, uRepo.APITokenOptions{Scopes: req.Scopes, ExpiresAt: req.ExpiresAt, CircleID: req.CircleID})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to store the token"})
		return
	}

	type createTokenResponse struct {
		Scopes    []string   `json:"scopes"`
		ExpiresAt *time.Time `json:"expiresAt"`
		CircleID  *int       `json:"circleId"`
		ID        int        `json:"id"`
		Name      string     `json:"name"`
		UserID    int        `json:"userId"`
		Token     string     `json:"token"`
		Prefix    *string    `json:"prefix"`
		CreatedAt time.Time  `json:"createdAt"`
	}
	resModel := createTokenResponse{
		Scopes: tokenModel.Scopes, ExpiresAt: tokenModel.ExpiresAt, CircleID: tokenModel.CircleID,
		ID:        tokenModel.ID,
		Name:      tokenModel.Name,
		UserID:    tokenModel.UserID,
		Token:     uModel.BuildFullToken(uModel.APITokenPrefix, tokenBody),
		Prefix:    tokenModel.Prefix,
		CreatedAt: tokenModel.CreatedAt,
	}

	response := gin.H{"res": resModel}

	c.JSON(http.StatusOK, response)
}

const tokenMask = "********" // Used for masking the token to display it after creation (8 asterisks)

// GetAllUserToken godoc
//
//	@Summary		List my API tokens
//	@Description	Tokens are returned masked.
//	@Tags			users
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Success		200	{object}	map[string]interface{}	"res: [{id, name, userId, maskedToken, createdAt}]"
//	@Failure		401	{object}	map[string]string		"error: User not authenticated"
//	@Failure		500	{object}	map[string]string		"error: Failed to get user tokens"
//	@Router			/api/v1/users/tokens [get]
func (h *Handler) GetAllUserToken(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	tokens, err := h.userRepo.GetAllUserTokens(c, currentUser.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get user tokens"})
		return
	}

	type listTokenResponse struct {
		ID          int        `json:"id"`
		Name        string     `json:"name"`
		UserID      int        `json:"userId"`
		Scopes      []string   `json:"scopes"`
		ExpiresAt   *time.Time `json:"expiresAt"`
		RevokedAt   *time.Time `json:"revokedAt"`
		LastUsedAt  *time.Time `json:"lastUsedAt"`
		CircleID    *int       `json:"circleId"`
		MaskedToken *string    `json:"maskedToken"`
		CreatedAt   time.Time  `json:"createdAt"`
	}
	resModels := make([]listTokenResponse, len(tokens))
	for i := range tokens {
		resModels[i] = listTokenResponse{
			Scopes: tokens[i].Scopes, ExpiresAt: tokens[i].ExpiresAt, RevokedAt: tokens[i].RevokedAt, LastUsedAt: tokens[i].LastUsedAt, CircleID: tokens[i].CircleID,
			ID:        tokens[i].ID,
			Name:      tokens[i].Name,
			UserID:    tokens[i].UserID,
			CreatedAt: tokens[i].CreatedAt,
		}
		if tokens[i].Prefix != nil && tokens[i].Suffix != nil {
			maskedToken := fmt.Sprintf("%s%s%s", *tokens[i].Prefix, tokenMask, *tokens[i].Suffix)
			resModels[i].MaskedToken = &maskedToken
		}
	}

	c.JSON(http.StatusOK, gin.H{"res": resModels})

}

// DeleteUserToken godoc
//
//	@Summary	Delete an API token
//	@Tags		users
//	@Produce	json
//	@Security	JWTKeyAuth
//	@Security	APIKeyAuth
//	@Param		id	path		int					true	"Token ID"
//	@Success	200	{object}	map[string]string	"empty object"
//	@Failure	401	{object}	map[string]string	"error: User not authenticated"
//	@Failure	500	{object}	map[string]string	"error: Failed to delete the token"
//	@Router		/api/v1/users/tokens/{id} [delete]
func (h *Handler) DeleteUserToken(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	tokenID := c.Param("id")

	err := h.userRepo.DeleteAPIToken(c, currentUser.ID, tokenID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete the token"})
		return
	}

	c.JSON(http.StatusOK, gin.H{})
}

// GetNotificationPreference returns the current user's notification profile
// and overrides, plus the resolved (profile ⊕ overrides) value for every
// known event type so clients don't need to re-implement the resolution rule.
//
//	@Summary	Get my notification preferences
//	@Tags		users
//	@Produce	json
//	@Security	JWTKeyAuth
//	@Security	APIKeyAuth
//	@Success	200	{object}	map[string]interface{}	"profile, overrides, digestHour, effective"
//	@Failure	401	{object}	map[string]string		"error: User not authenticated"
//	@Failure	500	{object}	map[string]string		"error: Failed to get notification preference"
//	@Router		/api/v1/users/notifications/preferences [get]
func (h *Handler) GetNotificationPreference(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	pref, err := h.userRepo.GetNotificationPreference(c, currentUser.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get notification preference"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"profile":    pref.Profile,
		"overrides":  pref.Overrides,
		"digestHour": pref.DigestHour,
		"effective":  resolvedNotificationPreference(pref),
	})
}

type UpdateNotificationPreferenceReq struct {
	// swaggertype/enums: the alias constants (NotificationProfileDefault, ...)
	// would otherwise be listed twice in the generated enum.
	Profile   uModel.NotificationProfile   `json:"profile" binding:"required,oneof=balanced planner just_in_time persistent quiet custom" swaggertype:"string" enums:"balanced,planner,just_in_time,persistent,quiet,custom"`
	Overrides uModel.NotificationOverrides `json:"overrides"`
	// DigestHour is a pointer so an omitted field leaves the previously saved
	// hour untouched instead of resetting it to 0 (midnight).
	DigestHour *int `json:"digestHour" binding:"omitempty,gte=0,lte=23"`
}

// UpdateNotificationPreference godoc
//
//	@Summary		Update my notification preferences
//	@Description	Omitting digestHour keeps the saved hour.
//	@Tags			users
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			request	body		UpdateNotificationPreferenceReq	true	"Preferences"
//	@Success		200		{object}	map[string]interface{}			"profile, overrides, digestHour, effective"
//	@Failure		400		{object}	map[string]string				"error: Invalid request"
//	@Failure		401		{object}	map[string]string				"error: User not authenticated"
//	@Failure		500		{object}	map[string]string				"error: Failed to update notification preference"
//	@Router			/api/v1/users/notifications/preferences [put]
func (h *Handler) UpdateNotificationPreference(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	var req UpdateNotificationPreferenceReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request: " + err.Error()})
		return
	}

	current, err := h.userRepo.GetNotificationPreference(c, currentUser.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load existing notification preference"})
		return
	}

	// Picking a different named profile means "give me this profile's posture",
	// so any overrides carried over from the previous one are dropped. Without
	// this a client that posts back the resolved set it was showing (every event
	// type, not just the flipped ones) would pin the old behavior and make the
	// new profile cosmetic. Custom is exempt: it *is* the overrides.
	overrides := req.Overrides
	if req.Profile != current.Profile && req.Profile != uModel.NotificationProfileCustom {
		overrides = nil
	}

	profile := req.Profile
	sparse := uModel.SparseOverrides(profile, overrides)

	// A request still asking for a plus-only type (an older client that doesn't
	// know about the gate) is saved as the nearest free posture instead of
	// being refused. The response then describes what was actually saved, so an
	// unaware client re-renders the real state.
	if !current.IsPlus {
		profile, sparse = uModel.DowngradeToFree(profile, sparse)
	}

	pref := &uModel.UserNotificationPreference{
		UserID:     currentUser.ID,
		Profile:    profile,
		Overrides:  sparse,
		DigestHour: current.DigestHour,
		IsPlus:     current.IsPlus,
	}
	if req.DigestHour != nil {
		pref.DigestHour = *req.DigestHour
	}

	if err := h.userRepo.UpsertNotificationPreference(c, pref); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update notification preference"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"profile":    pref.Profile,
		"overrides":  pref.Overrides,
		"digestHour": pref.DigestHour,
		"effective":  resolvedNotificationPreference(pref),
	})
}

// resolvedNotificationPreference returns the on/off value for every known
// event type after applying overrides on top of the profile default.
func resolvedNotificationPreference(pref *uModel.UserNotificationPreference) map[uModel.NotificationEventType]bool {
	eventTypes := uModel.AllEventTypes()
	resolved := make(map[uModel.NotificationEventType]bool, len(eventTypes))
	for _, t := range eventTypes {
		resolved[t] = pref.Enabled(t)
	}
	return resolved
}

// maxNotificationTargetLength bounds a target id. Chat ids and user keys are
// short; a Discord webhook URL is the longest thing that belongs here.
const maxNotificationTargetLength = 2048

// validateNotificationTarget checks a notification target before it is
// stored. The Discord target is a webhook URL the server posts to, so it gets
// the full check; the others are opaque ids belonging to their provider.
func validateNotificationTarget(platform nModel.NotificationPlatform, target string) error {
	if strings.TrimSpace(target) == "" {
		return errors.New("notification target is required")
	}
	if len(target) > maxNotificationTargetLength {
		return fmt.Errorf("notification target is longer than %d characters", maxNotificationTargetLength)
	}
	if platform == nModel.NotificationPlatformDiscord {
		return webhook.ValidateDiscordWebhookURL(target)
	}
	return nil
}

// UpdateNotificationTarget godoc
//
//	@Summary		Set my notification target
//	@Description	Sets where notifications are delivered. type is 0 none (removes the target), 1 Telegram, 2 Pushover, 3 webhook, 4 Discord, 5 FCM.
//	@Tags			users
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			request	body		user.UpdateNotificationTarget.Request	true	"Target"
//	@Success		200		{object}	map[string]string						"empty object"
//	@Failure		400		{object}	map[string]string						"error: Invalid request, or an invalid target"
//	@Failure		401		{object}	map[string]string						"error: User not authenticated"
//	@Failure		500		{object}	map[string]string						"error: Failed to update notification target"
//	@Router			/api/v1/users/targets [put]
func (h *Handler) UpdateNotificationTarget(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	type Request struct {
		Type   nModel.NotificationPlatform `json:"type"`
		Target string                      `json:"target"`
	}

	var req Request
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request: " + err.Error()})
		return
	}
	if req.Type == nModel.NotificationPlatformNone {
		err := h.userRepo.DeleteNotificationTarget(c, currentUser.ID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete notification target"})
			return
		}
		c.JSON(http.StatusOK, gin.H{})
		return
	}

	if err := validateNotificationTarget(req.Type, req.Target); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	err := h.userRepo.UpdateNotificationTarget(c, currentUser.ID, req.Target, req.Type)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update notification target"})
		return
	}

	err = h.userRepo.UpdateNotificationTargetForAllNotifications(c, currentUser.ID, req.Target, req.Type)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update notification target for all notifications"})
		return
	}

	c.JSON(http.StatusOK, gin.H{})
}

// updateUserPasswordLoggedInOnly godoc
//
//	@Summary		Change my password
//	@Description	Not available on donetick.com.
//	@Tags			users
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			request	body		user.updateUserPasswordLoggedInOnly.RequestBody	true	"New password"
//	@Success		200		{object}	map[string]string								"empty object"
//	@Failure		400		{object}	map[string]string								"error: Invalid request"
//	@Failure		401		{object}	map[string]string								"error: User not authenticated"
//	@Failure		403		{object}	map[string]string								"error: This action is not allowed on donetick.com"
//	@Failure		500		{object}	map[string]string								"error: Unable to process password | Unable to reset password"
//	@Router			/api/v1/users/change_password [put]
func (h *Handler) updateUserPasswordLoggedInOnly(c *gin.Context) {
	if h.isDonetickDotCom {
		// only enable this feature for self-hosted instances
		c.JSON(http.StatusForbidden, gin.H{"error": "This action is not allowed on donetick.com"})
		return
	}
	logger := logging.FromContext(c)
	type RequestBody struct {
		Password string `json:"password" binding:"required,min=8,max=64"`
	}
	var body RequestBody
	if err := c.ShouldBindJSON(&body); err != nil {
		logger.Errorw("user.handler.resetAccountPassword failed to bind", "err", err)
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "Invalid request: " + err.Error(),
		})
		return
	}

	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	password, err := auth.EncodePassword(body.Password)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "Unable to process password",
		})
		return
	}

	err = h.userRepo.UpdatePasswordByUserId(c.Request.Context(), currentUser.ID, password)
	if err != nil {
		logger.Errorw("account.handler.resetAccountPassword failed to reset password", "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "Unable to reset password",
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{})
}

// setWebhook godoc
//
//	@Summary		Set the circle webhook
//	@Description	Sets or clears (url: null) the URL that receives circle events. Circle admins with Plus only.
//	@Tags			users
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			request	body		user.setWebhook.Request	true	"Webhook URL"
//	@Success		200		{object}	map[string]string		"empty object"
//	@Failure		400		{object}	map[string]string		"error: Invalid request, or an invalid URL"
//	@Failure		401		{object}	map[string]string		"error: User not authenticated"
//	@Failure		403		{object}	map[string]string		"error: This action is only available for Plus members | You are not an admin"
//	@Failure		500		{object}	map[string]string		"error: Failed to set webhook URL"
//	@Router			/api/v1/users/webhook [put]
func (h *Handler) setWebhook(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	type Request struct {
		URL *string `json:"url"`
	}

	var req Request
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request: " + err.Error()})
		return
	}

	if !currentUser.IsPlusMember() {
		c.JSON(http.StatusForbidden, gin.H{"error": "This action is only available for Plus members"})
		return
	}

	// get circle admins
	admins, err := h.circleRepo.GetCircleAdmins(c, currentUser.CircleID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get circle details"})
		return
	}

	// confirm that the user is an admin:
	isAdmin := false
	for _, admin := range admins {
		if admin.ID == currentUser.ID {
			isAdmin = true
			break
		}
	}
	if !isAdmin {
		c.JSON(http.StatusForbidden, gin.H{"error": "You are not an admin"})
		return
	}

	// A blank URL clears the webhook; anything else has to be a destination
	// this instance is willing to call.
	if req.URL != nil {
		if strings.TrimSpace(*req.URL) == "" {
			req.URL = nil
		} else if err := h.webhookPolicy.ValidateURL(c.Request.Context(), *req.URL); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}

	err = h.circleRepo.SetWebhookURL(c, currentUser.CircleID, req.URL)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to set webhook URL"})
		return
	}
	c.JSON(http.StatusOK, gin.H{})
}

// updateProfilePhoto godoc
//
//	@Summary	Upload my profile photo
//	@Tags		users
//	@Accept		multipart/form-data
//	@Produce	json
//	@Security	JWTKeyAuth
//	@Security	APIKeyAuth
//	@Param		file	formData	file				true	"Image file"
//	@Success	200		{object}	map[string]string	"sign: signed photo URL"
//	@Failure	400		{object}	map[string]string	"error: Invalid file | Invalid file extension"
//	@Failure	401		{object}	map[string]string	"error: User not authenticated"
//	@Failure	500		{object}	map[string]string	"error: Failed to save file | Failed to update profile photo"
//	@Router		/api/v1/users/profile_photo [post]
func (h *Handler) updateProfilePhoto(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	file, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid file"})
		return
	}
	fileExtension := file.Filename[strings.LastIndex(file.Filename, "."):]
	// validate file extension:
	if fileExtension != ".jpg" && fileExtension != ".jpeg" && fileExtension != ".png" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid file extension"})
		return
	}

	// Use a random UUID for the filename so the path is not guessable from
	// the username — this matters when the bucket is configured for public
	// reads (storage.public_read: true) and the URL is served unsigned.
	// UPDATE: we add back userID but kept the UUID to avoid collisions and make it unguessable.
	// the currentUser.ID help managing the storage usage for each user

	filename := fmt.Sprintf("profiles/%d/%s%s", currentUser.ID, uuid.New().String(), fileExtension)

	openedFile, err := file.Open()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to open file"})
		return
	}
	defer openedFile.Close()

	err = h.storage.SavePublic(c, filename, openedFile)
	if err != nil {
		logging.FromContext(c).Errorw("Failed to save profile photo", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save file"})
		return
	}

	// Resolve the URL before persisting. For S3 with a public bucket host this
	// is a permanent bare URL; for local or unconfigured public bucket it is a
	// raw path that SignIfLocal will sign on each read.
	photoURL, err := h.storage.GetPublicURL(c, filename)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to resolve profile photo URL"})
		return
	}

	// Resolve managed URLs back to storage keys, but never delete external
	// images or keys outside this user's own profile directory.
	if prev := h.previousProfilePhotoKey(c, currentUser.Image, currentUser.ID); prev != "" {
		// Legacy rows stored the storage base directory in the path
		// (e.g. "uploads/profiles/..."); storage.Delete expects a key
		// relative to BasePath.
		if idx := strings.Index(prev, "profiles/"); idx > 0 {
			prev = prev[idx:]
		}
		// prev ultimately comes from the user-editable Image field (see the
		// PUT /users handler), so a value like "profiles/../users/1/x.jpg"
		// would resolve outside the profiles/ tree once storage.Delete
		// cleans it, and "profiles/<other id>/x.jpg" would hit another user's
		// photo. Only delete keys that are still under this user's own
		// profiles/<id>/ prefix after cleaning.
		ownPrefix := fmt.Sprintf("profiles/%d/", currentUser.ID)
		if clean := path.Clean(prev); strings.HasPrefix(clean, ownPrefix) {
			// DeletePublic, not Delete: the photo was written with SavePublic,
			// so with a separate public bucket Delete would issue the request
			// against the private bucket and leave this one readable.
			if derr := h.storage.DeletePublic(c, []string{clean}); derr != nil {
				logging.FromContext(c).Warnw("Failed to delete previous profile photo", "path", clean, "error", derr)
			}
		}
	}

	err = h.userRepo.UpdateUserImage(c, currentUser.ID, photoURL)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update profile photo"})
		return
	}
	// SignIfLocal passes through https:// URLs unchanged, so the response is
	// correct regardless of whether a public bucket host is configured.
	c.JSON(http.StatusOK, gin.H{"sign": h.signer.SignIfLocal(photoURL)})
}

// previousProfilePhotoKey recognizes URLs produced by this storage backend.
// Compare origin and path rather than query strings: S3 presigned signatures
// expire and change, but the underlying object key remains stable. Ownership
// must be checked separately because Image is user-editable.
func (h *Handler) previousProfilePhotoKey(c *gin.Context, image string, userID int) string {
	if !strings.HasPrefix(image, "http://") && !strings.HasPrefix(image, "https://") {
		return image // Legacy/local paths are validated by the cleanup below.
	}
	previous, err := url.Parse(image)
	if err != nil || previous.User != nil {
		return ""
	}
	ownPrefix := fmt.Sprintf("profiles/%d/", userID)
	idx := strings.LastIndex(previous.Path, "/"+ownPrefix)
	if idx < 0 {
		return ""
	}
	key := previous.Path[idx+1:]
	if clean := path.Clean(key); clean != key || !strings.HasPrefix(clean, ownPrefix) {
		return ""
	}
	expectedURL, err := h.storage.GetPublicURL(c, key)
	if err != nil {
		return ""
	}
	expected, err := url.Parse(expectedURL)
	if err != nil || previous.Scheme != expected.Scheme || previous.Host != expected.Host || previous.Path != expected.Path {
		return ""
	}
	return key
}

// getStorageUsage godoc
//
//	@Summary	Get my storage usage
//	@Tags		users
//	@Produce	json
//	@Security	JWTKeyAuth
//	@Security	APIKeyAuth
//	@Success	200	{object}	map[string]map[string]int	"res: {used, total} in bytes"
//	@Failure	401	{object}	map[string]string			"error: User not authenticated"
//	@Failure	500	{object}	map[string]string			"error: Failed to get storage usage"
//	@Router		/api/v1/users/storage [get]
func (h *Handler) getStorageUsage(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	used, available, err := h.storageRepo.GetStorageStats(c, currentUser)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get storage usage"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"res": gin.H{
			"used":  used,
			"total": available,
		},
	})

}

// Account deletion request/response types
type AccountDeletionRequest struct {
	Password        string                 `json:"password" binding:"required"`
	TransferOptions []CircleTransferOption `json:"transferOptions,omitempty"`
	Confirmation    string                 `json:"confirmation" binding:"required"` // Must be "DELETE"
}

type AccountDeletionCheckRequest struct {
	Password string `json:"password" binding:"required"`
}

// checkAccountDeletion godoc
//
//	@Summary		Preview account deletion
//	@Description	Dry run: reports what deleting the account would remove and whether circle ownership must be transferred first.
//	@Tags			users
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			request	body		AccountDeletionCheckRequest	true	"Current password"
//	@Success		200		{object}	DeletionResult				"deletion preview"
//	@Failure		400		{object}	map[string]string			"error: Invalid password"
//	@Failure		401		{object}	map[string]string			"error: User not authenticated"
//	@Failure		500		{object}	map[string]string			"error: Failed to check account deletion"
//	@Router			/api/v1/users/delete/check [post]
func (h *Handler) checkAccountDeletion(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	var req AccountDeletionCheckRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Verify password
	if auth.Matches(currentUser.Password, req.Password) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid password"})
		return
	}

	// Check what would be deleted (dry run)
	result, err := h.deletionService.CheckUserAccountDeletion(c.Request.Context(), currentUser.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check account deletion: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, result)
}

// deleteAccount godoc
//
//	@Summary		Delete my account
//	@Description	Permanently deletes the account. confirmation must be DELETE. Returns 400 with the deletion result when circle ownership still has to be transferred (see transferOptions).
//	@Tags			users
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			request	body		AccountDeletionRequest	true	"Password, confirmation and transfer choices"
//	@Success		200		{object}	DeletionResult			"deletion result"
//	@Failure		400		{object}	DeletionResult			"transfer required, or error: Confirmation text must be DELETE"
//	@Failure		401		{object}	map[string]string		"error: User not authenticated | Invalid password"
//	@Failure		500		{object}	map[string]string		"error: Failed to delete account"
//	@Router			/api/v1/users/delete [delete]
func (h *Handler) deleteAccount(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	var req AccountDeletionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Validate confirmation text
	if req.Confirmation != "DELETE" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Confirmation text must be 'DELETE'"})
		return
	}

	// Verify password
	if auth.Matches(currentUser.Password, req.Password) != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid password"})
		return
	}

	// Perform account deletion
	result, err := h.deletionService.DeleteUserAccount(c.Request.Context(), currentUser.ID, req.TransferOptions)
	if err != nil {
		logging.DefaultLogger().Errorf("Failed to delete account for user %d: %v", currentUser.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete account: " + err.Error()})
		return
	}

	if !result.Success {
		c.JSON(http.StatusBadRequest, result)
		return
	}

	// Log the account deletion
	logging.DefaultLogger().Infof("Account deleted successfully for user %d (%s)", currentUser.ID, currentUser.Username)

	c.JSON(http.StatusOK, result)
}

// Child User Management endpoints

// CreateChildUserRequest represents the request to create a child user
type CreateChildUserRequest struct {
	ChildName   string `json:"childName" binding:"required,min=2,max=20"`
	DisplayName string `json:"displayName"`
	Password    string `json:"password" binding:"required,min=8,max=64"`
}

// UpdateChildPasswordRequest represents the request to update a child user's password
type UpdateChildPasswordRequest struct {
	ChildUserID int    `json:"childUserId" binding:"required"`
	Password    string `json:"password" binding:"required,min=8,max=64"`
}

// ChildUserResponse represents the response for child user operations
type ChildUserResponse struct {
	ID          int    `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
	UserType    string `json:"userType"`
	CreatedAt   string `json:"createdAt"`
}

// createChildUser godoc
//
//	@Summary		Create a sub-account
//	@Description	Creates a child user in the parent's circle. Parent users only.
//	@Tags			users
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			request	body		CreateChildUserRequest			true	"Sub-account"
//	@Success		201		{object}	map[string]ChildUserResponse	"res: created sub-account"
//	@Failure		400		{object}	map[string]string				"error: Invalid request | Invalid child username format"
//	@Failure		401		{object}	map[string]string				"error: User not authenticated"
//	@Failure		403		{object}	map[string]string				"error: Only parent users can create child accounts | Maximum subaccounts reached"
//	@Failure		500		{object}	map[string]string				"error: Failed to create child user"
//	@Router			/api/v1/users/subaccounts [post]
func (h *Handler) createChildUser(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	// Only parent users can create child users
	if currentUser.UserType != uModel.UserTypeParent {
		c.JSON(http.StatusForbidden, gin.H{"error": "Only parent users can create child accounts"})
		return
	}

	var req CreateChildUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Check current child user count to enforce limit (only for donetick.com)
	if h.isDonetickDotCom {
		currentChildCount, err := h.userRepo.GetChildUserCount(c, currentUser.ID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check existing subaccounts"})
			return
		}

		maxSubaccounts := h.maxSubaccounts
		if currentUser.IsPlusMember() {
			maxSubaccounts = h.plusMaxSubaccounts
		}

		if int(currentChildCount) >= maxSubaccounts {
			c.JSON(http.StatusForbidden, gin.H{
				"error": fmt.Sprintf("Maximum of %d subaccounts allowed per account", maxSubaccounts),
			})
			return
		}
	}
	// Validate username and child username:
	if !utils.IsValidUsername(currentUser.Username) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid parent username format"})
		return
	}
	if !utils.IsValidUsername(req.ChildName) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid child username format"})
		return
	}

	// Generate child username
	childUsername := uModel.GenerateChildUsername(currentUser.Username, req.ChildName)

	// Set default display name if not provided
	if req.DisplayName == "" {
		req.DisplayName = req.ChildName
	}

	// Encode password
	encodedPassword, err := auth.EncodePassword(req.Password)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to process password"})
		return
	}

	// Create child user
	childUser := &uModel.User{
		Username:     childUsername,
		DisplayName:  html.EscapeString(req.DisplayName),
		Password:     encodedPassword,
		CircleID:     currentUser.CircleID,
		ParentUserID: &currentUser.ID,
		UserType:     uModel.UserTypeChild,
		Provider:     uModel.AuthProviderDonetick,
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}

	// Validate child user
	if err := childUser.ValidateChildUser(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	createdUser, err := h.userRepo.CreateUser(c, childUser)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create child user"})
		return
	}

	// Add child user to the same circle as parent
	if err := h.circleRepo.AddUserToCircle(c, &cModel.UserCircle{
		UserID:    createdUser.ID,
		CircleID:  currentUser.CircleID,
		Role:      "member", // Child users are members, not admins
		IsActive:  true,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to add child user to circle"})
		return
	}

	response := ChildUserResponse{
		ID:          createdUser.ID,
		Username:    createdUser.Username,
		DisplayName: createdUser.DisplayName,
		UserType:    "child",
		CreatedAt:   createdUser.CreatedAt.Format(time.RFC3339),
	}

	c.JSON(http.StatusCreated, gin.H{"res": response})
}

// updateChildPassword godoc
//
//	@Summary		Change a sub-account's password
//	@Description	Parent users only, for their own sub-accounts.
//	@Tags			users
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			request	body		UpdateChildPasswordRequest	true	"Sub-account and new password"
//	@Success		200		{object}	map[string]string			"message: Child user password updated successfully"
//	@Failure		400		{object}	map[string]string			"error: Invalid request"
//	@Failure		401		{object}	map[string]string			"error: User not authenticated"
//	@Failure		403		{object}	map[string]string			"error: Only parent users can update child passwords | You can only update passwords for your own child users"
//	@Failure		404		{object}	map[string]string			"error: Child user not found"
//	@Failure		500		{object}	map[string]string			"error: Failed to update password"
//	@Router			/api/v1/users/subaccounts/password [put]
func (h *Handler) updateChildPassword(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	// Only parent users can update child passwords
	if currentUser.UserType != uModel.UserTypeParent {
		c.JSON(http.StatusForbidden, gin.H{"error": "Only parent users can update child passwords"})
		return
	}

	var req UpdateChildPasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Verify that the child user belongs to the current parent
	childUser, err := h.userRepo.GetUserByID(c, req.ChildUserID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Child user not found"})
		return
	}

	if childUser.ParentUserID == nil || *childUser.ParentUserID != currentUser.ID {
		c.JSON(http.StatusForbidden, gin.H{"error": "You can only update passwords for your own child users"})
		return
	}

	// Encode new password
	encodedPassword, err := auth.EncodePassword(req.Password)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to process password"})
		return
	}

	// Update password
	err = h.userRepo.UpdatePasswordByUserId(c.Request.Context(), req.ChildUserID, encodedPassword)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update password"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Child user password updated successfully"})
}

// deleteChildUser godoc
//
//	@Summary		Delete a sub-account
//	@Description	Parent users only, for their own sub-accounts.
//	@Tags			users
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			id	path		int					true	"Sub-account user ID"
//	@Success		200	{object}	map[string]string	"message: Child user deleted successfully"
//	@Failure		400	{object}	map[string]string	"error: Child user ID is required | Invalid child user ID"
//	@Failure		401	{object}	map[string]string	"error: User not authenticated"
//	@Failure		403	{object}	map[string]string	"error: Only parent users can delete child accounts | You can only delete your own child users"
//	@Failure		404	{object}	map[string]string	"error: Child user not found"
//	@Failure		500	{object}	map[string]string	"error: Failed to delete child user"
//	@Router			/api/v1/users/subaccounts/{id} [delete]
func (h *Handler) deleteChildUser(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	// Only parent users can delete child users
	if currentUser.UserType != uModel.UserTypeParent {
		c.JSON(http.StatusForbidden, gin.H{"error": "Only parent users can delete child accounts"})
		return
	}

	childUserID := c.Param("id")
	if childUserID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Child user ID is required"})
		return
	}

	// Parse child user ID
	childID := 0
	if _, err := fmt.Sscanf(childUserID, "%d", &childID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid child user ID"})
		return
	}

	// Verify that the child user belongs to the current parent
	childUser, err := h.userRepo.GetUserByID(c, childID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Child user not found"})
		return
	}

	if childUser.ParentUserID == nil || *childUser.ParentUserID != currentUser.ID {
		c.JSON(http.StatusForbidden, gin.H{"error": "You can only delete your own child users"})
		return
	}

	// Delete child user account (this will cascade delete all associated data)
	result, err := h.deletionService.DeleteUserAccount(c.Request.Context(), childID, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete child user: " + err.Error()})
		return
	}

	if !result.Success {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete child user"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Child user deleted successfully"})
}

// getChildUsers godoc
//
//	@Summary		List my sub-accounts
//	@Description	Parent users only.
//	@Tags			users
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Success		200	{object}	map[string][]ChildUserResponse	"res: sub-accounts"
//	@Failure		401	{object}	map[string]string				"error: User not authenticated"
//	@Failure		403	{object}	map[string]string				"error: Only parent users can view child accounts"
//	@Failure		500	{object}	map[string]string				"error: Failed to get child users"
//	@Router			/api/v1/users/subaccounts [get]
func (h *Handler) getChildUsers(c *gin.Context) {
	currentUser, ok := auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	// Only parent users can view child users
	if currentUser.UserType != uModel.UserTypeParent {
		c.JSON(http.StatusForbidden, gin.H{"error": "Only parent users can view child accounts"})
		return
	}

	childUsers, err := h.userRepo.GetChildUsersByParentID(c, currentUser.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get child users"})
		return
	}

	var response []ChildUserResponse
	for _, child := range childUsers {
		response = append(response, ChildUserResponse{
			ID:          child.ID,
			Username:    child.Username,
			DisplayName: child.DisplayName,
			UserType:    "child",
			CreatedAt:   child.CreatedAt.Format(time.RFC3339),
		})
	}

	c.JSON(http.StatusOK, gin.H{"res": response})
}

// RefreshRequest represents a refresh token request
type RefreshRequest struct {
	RefreshToken string `json:"refreshToken"`
}

// logout handles user logout by clearing cookies and revoking refresh tokens
//
//	@Summary		Log out
//	@Description	Revokes the refresh token (from the refresh_token cookie, or refreshToken in the body) and clears the auth cookies. Always succeeds.
//	@Tags			users
//	@Accept			json
//	@Produce		json
//	@Security		JWTKeyAuth
//	@Security		APIKeyAuth
//	@Param			request	body		RefreshRequest		false	"Refresh token, if not sent as a cookie"
//	@Success		200		{object}	map[string]string	"message: Logged out successfully"
//	@Router			/api/v1/users/logout [post]
func (h *Handler) logout(c *gin.Context) {
	logger := logging.FromContext(c)

	// Try to get refresh token from cookie first (httpOnly), fallback to body
	refreshToken, err := c.Cookie("refresh_token")
	if err != nil {
		// Fallback to JSON body for backward compatibility
		var req RefreshRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			// No token provided, but logout should still succeed
			refreshToken = ""
		} else {
			refreshToken = req.RefreshToken
		}
	}

	// Revoke the refresh token if we have one
	if refreshToken != "" {
		// Hash the refresh token before looking it up (tokens are stored hashed)
		tokenHash := hashToken(refreshToken)

		// Get the session by token hash
		session, err := h.userRepo.GetUserSessionByTokenHash(c.Request.Context(), tokenHash)
		if err != nil {
			logger.Infow("Refresh token session not found during logout", "note", "Token may already be expired or invalid")
			// Don't return error - logout should always succeed from client perspective
		} else {
			// Revoke the session
			if err := h.userRepo.RevokeSession(c.Request.Context(), session.ID); err != nil {
				logger.Errorw("Failed to revoke session during logout", "error", err)
				// Don't return error - logout should always succeed from client perspective
			}
		}
	}

	// Clear the httpOnly cookie by setting it with negative max age
	c.SetCookie("refresh_token", "", 0, "/", "", true, true)

	// Also clear any access token cookie if it exists
	c.SetCookie("access_token", "", 0, "/", "", true, true)

	c.JSON(http.StatusOK, gin.H{
		"message": "Logged out successfully",
	})
}

// hashToken creates a SHA-256 hash of the token for database lookup
func hashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

// passwordAuthDisabled rejects password-based auth requests (signup, login,
// password reset) when the instance is configured as SSO-only via
// disable_password_auth (#438).
func passwordAuthDisabled() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
			"error": "Password authentication is disabled on this instance. Please sign in with SSO.",
		})
	}
}

func Routes(router *gin.Engine, h *Handler, jwtAuth *jwt.GinJWTMiddleware, multiAuthMiddleware *auth.MultiAuthMiddleware, limiter *limiter.Limiter, cfg *config.Config) {

	userRoutes := router.Group("api/v1/users")
	userRoutes.Use(multiAuthMiddleware.MiddlewareFunc(), utils.RateLimitMiddleware(limiter))
	{
		userRoutes.GET("/", h.GetAllUsers())
		userRoutes.GET("/profile", h.GetUserProfile)
		userRoutes.PUT("", h.UpdateUserDetails)
		userRoutes.POST("/tokens", h.CreateLongLivedToken)
		userRoutes.PUT("/tokens/:id", h.UpdateAPIToken)
		userRoutes.GET("/tokens/scopes", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"res": auth.APITokenScopes()}) })
		userRoutes.GET("/tokens", h.GetAllUserToken)
		userRoutes.DELETE("/tokens/:id", h.DeleteUserToken)
		userRoutes.PUT("/webhook", h.setWebhook)
		userRoutes.PUT("/targets", h.UpdateNotificationTarget)
		userRoutes.GET("/notifications/preferences", h.GetNotificationPreference)
		userRoutes.PUT("/notifications/preferences", h.UpdateNotificationPreference)
		userRoutes.PUT("change_password", h.updateUserPasswordLoggedInOnly)
		userRoutes.POST("profile_photo", h.updateProfilePhoto)
		userRoutes.GET("storage", h.getStorageUsage)
		userRoutes.POST("/logout", h.logout) // Logout endpoint to clear cookies and expire refresh tokens

		// MFA endpoints
		userRoutes.GET("/mfa/status", h.getMFAStatus)
		userRoutes.POST("/mfa/setup", h.setupMFA)
		userRoutes.POST("/mfa/confirm", h.confirmMFA)
		userRoutes.POST("/mfa/disable", h.disableMFA)
		// userRoutes.POST("/mfa/regenerate-backup-codes", h.regenerateBackupCodes)

		// Account deletion endpoints
		userRoutes.POST("/delete/check", h.checkAccountDeletion)
		userRoutes.DELETE("/delete", h.deleteAccount)

		// Child user management endpoints
		userRoutes.POST("/subaccounts", h.createChildUser)
		userRoutes.GET("/subaccounts", h.getChildUsers)
		userRoutes.PUT("/subaccounts/password", h.updateChildPassword)
		userRoutes.DELETE("/subaccounts/:id", h.deleteChildUser)
	}

	// Create new auth handler for enhanced token management
	authHandler := auth.NewAuthHandler(h.tokenService, h.userRepo, jwtAuth, h.mfaService)

	authRoutes := router.Group("api/v1/auth")
	authRoutes.Use(utils.RateLimitMiddleware(limiter))
	{
		authRoutes.POST("/:provider/callback", h.thirdPartyAuthCallback)
		authRoutes.POST("refresh", authHandler.RefreshTokenHandler) // Changed from GET to POST
		authRoutes.POST("logout", authHandler.LogoutHandler)        // New logout endpoint
		authRoutes.POST("mfa/verify", h.verifyMFA)                  // Add MFA verification endpoint

		// Password-based auth (signup, login, password reset). When
		// disable_password_auth is set the instance is SSO-only, so these
		// routes are guarded and reject with 403 (#438).
		pwAuth := authRoutes.Group("")
		if cfg.DisablePasswordAuth {
			pwAuth.Use(passwordAuthDisabled())
		}
		pwAuth.POST("/", h.signUp)
		pwAuth.POST("login", authHandler.EnhancedLoginHandler) // Enhanced login with refresh tokens
		pwAuth.POST("login/legacy", jwtAuth.LoginHandler)      // Legacy login for backward compatibility
		pwAuth.POST("reset", h.resetPassword)
		pwAuth.POST("password", h.updateUserPassword)
	}

	// Protected auth routes (require JWT)
	protectedAuthRoutes := router.Group("api/v1/auth")
	protectedAuthRoutes.Use(jwtAuth.MiddlewareFunc(), utils.RateLimitMiddleware(limiter))
	{
		protectedAuthRoutes.POST("revoke-all", authHandler.RevokeAllHandler) // New revoke all endpoint
	}
}
