package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/JpUnique/go-dbms/internal/models"
	"github.com/JpUnique/go-dbms/internal/service"
	"github.com/JpUnique/go-dbms/internal/utils"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

type UploadJobHandler struct {
	service         *service.UploadJobService
	documentService *service.DocumentService
	folderService   *service.FolderService
	db              *pgxpool.Pool
}

func NewUploadJobHandler(
	service *service.UploadJobService,
	documentService *service.DocumentService,
	folderService *service.FolderService,
	db *pgxpool.Pool,
) *UploadJobHandler {
	return &UploadJobHandler{
		service:         service,
		documentService: documentService,
		folderService:   folderService,
		db:              db,
	}
}

func (h *UploadJobHandler) logAudit(c *gin.Context, action, resourceType string, resourceID *string, details map[string]interface{}) {
	uid, _ := c.Get("userId")
	id := uid.(string)
	ip, ua := c.ClientIP(), c.GetHeader("User-Agent")
	go utils.LogAudit(context.Background(), h.db, utils.AuditEntry{
		UserID:       &id,
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Details:      details,
		IPAddress:    &ip,
		UserAgent:    &ua,
	})
}

// ==============================
// LIST MY UPLOAD JOBS
// ==============================
func (h *UploadJobHandler) GetAll(c *gin.Context) {

	userID, _ := c.Get("userId")

	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "20"))

	jobs, err := h.service.ListJobs(c.Request.Context(), userID.(string), limit)
	if err != nil {
		utils.Error(c, http.StatusInternalServerError, "failed to fetch upload jobs")
		return
	}

	utils.Success(c, gin.H{"jobs": jobs})
}

// ==============================
// GET SINGLE UPLOAD JOB (+ items)
// ==============================
func (h *UploadJobHandler) GetOne(c *gin.Context) {

	userID, _ := c.Get("userId")
	role, _ := c.Get("role")
	jobID := c.Param("id")

	job, err := h.service.GetJob(c.Request.Context(), jobID, userID.(string), role.(string))
	if err != nil {
		if err == utils.ErrNotFound {
			utils.Error(c, http.StatusNotFound, "upload job not found")
			return
		}
		utils.Error(c, http.StatusInternalServerError, "failed to fetch upload job")
		return
	}

	utils.Success(c, gin.H{"job": job})
}

// ==============================
// BULK / FOLDER UPLOAD
// ==============================
// bulkUploadEntry describes one file in the "manifest" field: relative_path
// carries the dropped/picked folder structure (e.g. "ProjectX/Sub/file.pdf",
// matching File.webkitRelativePath on the frontend); the matching file part
// is named "file_<id>" so pairing never depends on field ordering.
type bulkUploadEntry struct {
	ID           string `json:"id"`
	RelativePath string `json:"relative_path"`
	Title        string `json:"title"`
}

func (h *UploadJobHandler) BulkUpload(c *gin.Context) {

	userID, _ := c.Get("userId")
	ownerID := userID.(string)

	form, err := c.MultipartForm()
	if err != nil {
		utils.Error(c, http.StatusBadRequest, "invalid multipart form")
		return
	}

	var manifest []bulkUploadEntry
	if err := json.Unmarshal([]byte(c.PostForm("manifest")), &manifest); err != nil || len(manifest) == 0 {
		utils.Error(c, http.StatusBadRequest, "manifest is required")
		return
	}

	department := c.PostForm("department")
	status := c.PostForm("status")

	var rootFolderID *string
	if v := c.PostForm("folder_id"); v != "" {
		rootFolderID = &v
	}
	var departmentPtr *string
	if department != "" {
		departmentPtr = &department
	}

	bigFileThreshold := bulkUploadBigFileThreshold()
	clamdAddr := os.Getenv("CLAMAV_URL")
	clamdRequired := os.Getenv("CLAMAV_REQUIRED") == "true"

	folderCache := map[string]*string{}
	isFolderUpload := false

	var createdDocs []*models.Document
	var items []models.UploadJobItem
	var uploadErrors []gin.H

	for _, entry := range manifest {

		fail := func(msg string) {
			uploadErrors = append(uploadErrors, gin.H{"relative_path": entry.RelativePath, "error": msg})
		}

		fileHeaders := form.File["file_"+entry.ID]
		if len(fileHeaders) == 0 {
			fail("file part missing")
			continue
		}
		fh := fileHeaders[0]

		f, err := fh.Open()
		if err != nil {
			fail("failed to open file")
			continue
		}
		buf := make([]byte, fh.Size)
		_, readErr := f.Read(buf)
		f.Close()
		if readErr != nil {
			fail("failed to read file")
			continue
		}

		if err := utils.ValidateFileType(fh.Filename, buf); err != nil {
			items = append(items, skippedItem(entry, fh.Size, err.Error()))
			fail(err.Error())
			continue
		}

		needsScan := false
		if clamdAddr != "" {
			if fh.Size >= bigFileThreshold {
				// Deferred to the background worker so a large batch
				// doesn't block the response on N synchronous AV scans.
				needsScan = true
			} else if scanErr := utils.ScanClamAV(clamdAddr, buf); scanErr != nil {
				isThreat := strings.Contains(scanErr.Error(), "threat detected")
				if clamdRequired || isThreat {
					msg := "rejected: " + scanErr.Error()
					items = append(items, skippedItem(entry, fh.Size, msg))
					fail(msg)
					continue
				}
			}
		}

		// Resolve the destination folder from the file's relative path,
		// creating any missing subfolder along the way. Cached per request
		// so a batch sharing subfolders doesn't repeat the same lookups —
		// the actual dedupe guarantee is the DB-level upsert underneath.
		dir := path.Dir(entry.RelativePath)
		var segments []string
		if dir != "." && dir != "/" && dir != "" {
			segments = strings.Split(strings.Trim(dir, "/"), "/")
			isFolderUpload = true
		}

		cacheKey := strings.Join(segments, "/")
		targetFolderID, ok := folderCache[cacheKey]
		if !ok {
			resolved, err := h.folderService.ResolvePath(c.Request.Context(), ownerID, rootFolderID, segments, departmentPtr)
			if err != nil {
				fail("failed to resolve destination folder")
				continue
			}
			targetFolderID = resolved
			folderCache[cacheKey] = resolved
		}

		folderIDValue := ""
		if targetFolderID != nil {
			folderIDValue = *targetFolderID
		}

		doc, err := h.documentService.Upload(
			c.Request.Context(),
			buf,
			fh.Filename,
			fh.Header.Get("Content-Type"),
			ownerID,
			service.UploadMeta{
				Title:      entry.Title,
				FolderID:   folderIDValue,
				Department: department,
				Status:     status,
			},
		)
		if err != nil {
			fail("upload failed")
			continue
		}

		createdDocs = append(createdDocs, doc)

		docID := doc.ID
		contentType := doc.FileType
		items = append(items, models.UploadJobItem{
			DocumentID:   &docID,
			RelativePath: entry.RelativePath,
			FileName:     doc.FileName,
			FileSize:     doc.FileSize,
			ContentType:  &contentType,
			NeedsScan:    needsScan,
		})
	}

	if len(items) == 0 {
		utils.Error(c, http.StatusUnprocessableEntity, "no files could be processed")
		return
	}

	kind := "bulk"
	if isFolderUpload {
		kind = "folder"
	}

	job := &models.UploadJob{
		OwnerID:    ownerID,
		Kind:       kind,
		Status:     "pending",
		RootFolder: rootFolderID,
	}

	createdJob, err := h.service.CreateJobWithItems(c.Request.Context(), job, items)
	if err != nil {
		utils.Error(c, http.StatusInternalServerError, "failed to create upload job")
		return
	}

	h.logAudit(c, "bulk_upload", "upload_job", &createdJob.ID, map[string]interface{}{
		"kind": kind, "total_items": len(items), "uploaded": len(createdDocs), "errors": len(uploadErrors),
	})

	utils.Created(c, gin.H{
		"job":       createdJob,
		"documents": createdDocs,
		"errors":    uploadErrors,
	})
}

func skippedItem(entry bulkUploadEntry, size int64, errMsg string) models.UploadJobItem {
	return models.UploadJobItem{
		RelativePath: entry.RelativePath,
		FileName:     entry.RelativePath[strings.LastIndex(entry.RelativePath, "/")+1:],
		FileSize:     size,
		Status:       "skipped",
		LastError:    &errMsg,
	}
}

func bulkUploadBigFileThreshold() int64 {
	const defaultThreshold = 10 * 1024 * 1024
	val := os.Getenv("UPLOAD_BIG_FILE_THRESHOLD_BYTES")
	if val == "" {
		return defaultThreshold
	}
	n, err := strconv.ParseInt(val, 10, 64)
	if err != nil || n <= 0 {
		return defaultThreshold
	}
	return n
}
