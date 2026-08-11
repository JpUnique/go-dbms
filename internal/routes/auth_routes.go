package routes

import (
	"time"

	"github.com/JpUnique/go-dbms/internal/handler"
	"github.com/JpUnique/go-dbms/internal/middleware"
	"github.com/gin-gonic/gin"
)

// RegisterAuthRoutes registers all authentication routes
func RegisterAuthRoutes(
	router *gin.RouterGroup,
	authHandler *handler.AuthHandler,
) {

	// =========================
	// AUTH ROUTES
	// =========================
	auth := router.Group("/auth")

	// 6-digit-code-guessing surfaces get a tighter limiter than the
	// general-purpose one (both are IP-based, in-memory, per-instance).
	codeGuessLimiter := middleware.NewRateLimiter(8, time.Minute)

	// PUBLIC
	auth.POST("/register", authHandler.Register)
	auth.POST("/login", authHandler.Login)
	auth.POST("/login/verify", codeGuessLimiter, authHandler.LoginVerify)
	auth.POST("/refresh", authHandler.Refresh)
	auth.POST("/reset-password", codeGuessLimiter, authHandler.ResetPasswordTwoFactor)

	// PROTECTED
	authProtected := auth.Group("/")
	authProtected.Use(middleware.AuthMiddleware())

	authProtected.POST("/logout", authHandler.Logout)
	authProtected.GET("/me", authHandler.Me)
	// Self-service password change is super-admin-only — regular users
	// can't change their own password; a super admin resets it for them
	// via POST /users/:id/reset-password instead.
	authProtected.PUT("/change-password", middleware.SuperAdminOnly(), authHandler.ChangePassword)

	authProtected.POST("/2fa/enable", authHandler.Enable2FA)
	authProtected.POST("/2fa/verify", authHandler.Verify2FA)

	// =========================
	// USER ROUTES
	// =========================
	users := router.Group("/users")
	users.Use(middleware.AuthMiddleware())

	// viewer endpoints
	users.PUT("/me", authHandler.UpdateProfile)

	users.GET("/preferences", authHandler.GetPreferences)
	users.PUT("/preferences", authHandler.UpdatePreferences)
	users.GET("/stats/departments", authHandler.GetDepartmentStats)
	users.GET("/directory", authHandler.GetDirectory) // workspace member list — any auth'd user

	// department-scoped user management — admin (own department only) or super_admin (everyone)
	users.GET("/department", middleware.DeptAdminOnly(), authHandler.GetDepartmentUsers)
	users.PATCH("/:id/role", middleware.DeptAdminOnly(), authHandler.UpdateUserRole)

	// user management endpoints — super admin only
	users.GET("", middleware.SuperAdminOnly(), authHandler.GetAllUsers)
	users.POST("", middleware.SuperAdminOnly(), authHandler.AdminCreateUser)
	users.PATCH("/:id", middleware.SuperAdminOnly(), authHandler.AdminUpdateUser)
	users.PATCH("/:id/status", middleware.SuperAdminOnly(), authHandler.AdminToggleStatus)
	users.POST("/:id/reset-password", middleware.SuperAdminOnly(), authHandler.AdminResetPassword)
	users.DELETE("/:id", middleware.SuperAdminOnly(), authHandler.AdminDeleteUser)
}
