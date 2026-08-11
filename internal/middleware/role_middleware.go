package middleware

import (
	"net/http"

	"github.com/JpUnique/go-dbms/internal/utils"
	"github.com/gin-gonic/gin"
)

// SuperAdminOnly ensures only super_admin users can access a route — the
// unrestricted, no-department-boundary tier (was called AdminOnly/"admin"
// before the admin role became department-scoped).
func SuperAdminOnly() gin.HandlerFunc {

	return func(c *gin.Context) {

		role, exists := c.Get("role")
		if !exists {
			utils.Error(c, http.StatusUnauthorized, "unauthorized")
			c.Abort()
			return
		}

		if role.(string) != "super_admin" {
			utils.Error(c, http.StatusForbidden, "super admin access required")
			c.Abort()
			return
		}

		c.Next()
	}
}

// DeptAdminOnly ensures the caller is at least a department-scoped admin —
// either "admin" or "super_admin". Route handlers behind this still need to
// apply their own department scoping for plain "admin" callers; this only
// gates out editor/viewer.
func DeptAdminOnly() gin.HandlerFunc {

	return func(c *gin.Context) {

		role, exists := c.Get("role")
		if !exists {
			utils.Error(c, http.StatusUnauthorized, "unauthorized")
			c.Abort()
			return
		}

		r := role.(string)
		if r != "admin" && r != "super_admin" {
			utils.Error(c, http.StatusForbidden, "admin access required")
			c.Abort()
			return
		}

		c.Next()
	}
}
