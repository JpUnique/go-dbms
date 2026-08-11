package routes

import (
	"github.com/JpUnique/go-dbms/internal/handler"
	"github.com/JpUnique/go-dbms/internal/middleware"
	"github.com/gin-gonic/gin"
)

// RegisterUploadJobRoutes registers polling endpoints for background
// upload/indexing jobs (see internal/worker).
func RegisterUploadJobRoutes(
	router *gin.RouterGroup,
	uploadJobHandler *handler.UploadJobHandler,
) {

	jobs := router.Group("/upload-jobs")
	jobs.Use(middleware.AuthMiddleware())

	jobs.GET("", uploadJobHandler.GetAll)
	jobs.GET("/:id", uploadJobHandler.GetOne)

	router.POST("/documents/bulk-upload", middleware.AuthMiddleware(), uploadJobHandler.BulkUpload)
}
