package service

import (
	"context"
	"fmt"
	"log"

	"github.com/JpUnique/go-dbms/internal/models"
	"github.com/JpUnique/go-dbms/internal/repository"
	"github.com/JpUnique/go-dbms/internal/storage"
	"github.com/JpUnique/go-dbms/internal/utils"
)

type DocumentService struct {
	repo         *repository.DocumentRepository
	userRepo     *repository.UserRepository
	folderRepo   *repository.FolderRepository
	uploadJobSvc *UploadJobService
}

func NewDocumentService(
	repo *repository.DocumentRepository,
	userRepo *repository.UserRepository,
	folderRepo *repository.FolderRepository,
	uploadJobSvc *UploadJobService,
) *DocumentService {
	return &DocumentService{repo: repo, userRepo: userRepo, folderRepo: folderRepo, uploadJobSvc: uploadJobSvc}
}

// defaultDepartment falls back to the given user's own profile department —
// used whenever an operation (upload, copy) doesn't have an explicit
// department, so a document still lands somewhere discoverable via
// department-scoped visibility instead of with no department at all.
func (s *DocumentService) defaultDepartment(ctx context.Context, userID string) *string {
	uploader, err := s.userRepo.GetByID(ctx, userID)
	if err != nil || uploader == nil || uploader.Department == nil || *uploader.Department == "" {
		return nil
	}
	return uploader.Department
}

// resolveScope delegates to the shared resolveDeptScope (see scope.go) —
// kept as a method for a minimal diff at every existing call site below.
func (s *DocumentService) resolveScope(ctx context.Context, userID, role string) (isAdmin bool, department *string, err error) {
	return resolveDeptScope(ctx, s.userRepo, userID, role)
}

// ==============================
// UPLOAD DOCUMENT
// ==============================
type UploadMeta struct {
	Title       string
	Description string
	FolderID    string
	Department  string
	Status      string
}

func (s *DocumentService) Upload(
	ctx context.Context,
	file []byte,
	fileName string,
	fileType string,
	userID string,
	meta UploadMeta,
) (*models.Document, error) {

	fileKey := storage.GenerateFileKey(fileName)

	if err := storage.Upload(userID, fileKey, file, fileType); err != nil {
		return nil, fmt.Errorf("document service upload: storage upload: %w", err)
	}

	title := meta.Title
	if title == "" {
		title = fileName
	}

	doc := &models.Document{
		Title:    title,
		FileName: fileName,
		FileKey:  fileKey,
		FileType: fileType,
		FileSize: int64(len(file)),
		OwnerID:  userID,
		Status:   meta.Status,
	}
	if meta.Description != "" {
		doc.Description = &meta.Description
	}
	if meta.FolderID != "" {
		doc.FolderID = &meta.FolderID
	}
	if meta.Department != "" {
		doc.Department = &meta.Department
	} else {
		// The upload form doesn't collect a department — default to the
		// uploader's own profile department so it's actually discoverable
		// via department-scoped visibility and the admin Departments page,
		// instead of silently landing with no department at all.
		doc.Department = s.defaultDepartment(ctx, userID)
	}

	if err := s.repo.Create(ctx, doc); err != nil {
		return nil, fmt.Errorf("document service upload: save document: %w", err)
	}

	return doc, nil
}

// ==============================
// COPY DOCUMENT
// ==============================
// Copy duplicates a document's bytes (server-side, via MinIO's own copy —
// no bytes pass through this process) and creates a brand-new document row
// owned by the caller. Folders have no cross-user sharing model, so a copy
// always becomes the caller's own document — "duplicate into my library,"
// not "share in place." The new copy gets its own RAG index entry, since
// document_chunks rows are keyed to a single document_id and can't be
// shared between the source and the copy.
func (s *DocumentService) Copy(
	ctx context.Context,
	docID string,
	userID string,
	role string,
	destFolderID *string,
) (*models.Document, error) {

	isAdmin, department, err := s.resolveScope(ctx, userID, role)
	if err != nil {
		return nil, fmt.Errorf("document service copy: %w", err)
	}

	src, err := s.repo.GetByID(ctx, docID, userID, isAdmin, department)
	if err != nil {
		return nil, fmt.Errorf("document service copy: %w", err)
	}
	if src == nil {
		return nil, utils.ErrNotFound
	}

	if destFolderID != nil && *destFolderID != "" {
		folder, err := s.folderRepo.GetByID(ctx, *destFolderID, userID)
		if err != nil {
			return nil, fmt.Errorf("document service copy: validate folder: %w", err)
		}
		if folder == nil {
			return nil, utils.ErrInvalidInput
		}
	}

	newFileKey := storage.GenerateFileKey(src.FileName)
	if err := storage.CopyObject(src.OwnerID, src.FileKey, userID, newFileKey); err != nil {
		return nil, fmt.Errorf("document service copy: storage copy: %w", err)
	}

	doc := &models.Document{
		Title:      src.Title + " (copy)",
		FileName:   src.FileName,
		FileKey:    newFileKey,
		FileType:   src.FileType,
		FileSize:   src.FileSize,
		OwnerID:    userID,
		Status:     "draft",
		FolderID:   destFolderID,
		Department: s.defaultDepartment(ctx, userID),
	}

	if err := s.repo.Create(ctx, doc); err != nil {
		return nil, fmt.Errorf("document service copy: save document: %w", err)
	}

	if s.uploadJobSvc != nil {
		if _, err := s.uploadJobSvc.EnqueueSingleUpload(ctx, userID, doc.ID, doc.FileName, doc.FileSize); err != nil {
			// Non-fatal — the copy itself succeeded; it just won't be
			// searchable via chat until the next time it's touched.
			log.Printf("document service copy: enqueue indexing for %s: %v", doc.ID, err)
		}
	}

	return doc, nil
}

// ==============================
// GET ALL DOCUMENTS
// ==============================

func (s *DocumentService) GetAll(
	ctx context.Context,
	userID string,
) ([]models.Document, error) {

	docs, err := s.repo.GetByUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("document service get all: %w", err)
	}

	return docs, nil
}

// ==============================
// GET DOCUMENT BY ID
// ==============================
func (s *DocumentService) GetByID(
	ctx context.Context,
	docID string,
	userID string,
	role string,
) (*models.Document, error) {

	isAdmin, department, err := s.resolveScope(ctx, userID, role)
	if err != nil {
		return nil, fmt.Errorf("document service get by id: %w", err)
	}

	doc, err := s.repo.GetByID(ctx, docID, userID, isAdmin, department)
	if err != nil {
		return nil, fmt.Errorf("document service get by id: %w", err)
	}

	if doc == nil {
		return nil, utils.ErrNotFound
	}

	return doc, nil
}

// ==============================
// DOWNLOAD DOCUMENT
// ==============================
func (s *DocumentService) GetDownloadURL(
	ctx context.Context,
	docID string,
	userID string,
	role string,
) (string, string, error) {

	isAdmin, department, err := s.resolveScope(ctx, userID, role)
	if err != nil {
		return "", "", fmt.Errorf("document service download: %w", err)
	}

	doc, err := s.repo.GetByIDForDownload(ctx, docID, userID, isAdmin, department)
	if err != nil {
		return "", "", fmt.Errorf("document service download: %w", err)
	}

	if doc == nil {
		return "", "", utils.ErrNotFound
	}

	// The file lives in the OWNER's bucket regardless of who's downloading
	// it (a shared, non-owner user has their own separate bucket).
	url, err := storage.GetDownloadURL(doc.OwnerID, doc.FileKey)
	if err != nil {
		return "", "", fmt.Errorf("document service download: generate url: %w", err)
	}

	return url, doc.FileName, nil
}

// ==============================
// DELETE DOCUMENT
// ==============================
func (s *DocumentService) Update(
	ctx context.Context,
	docID string,
	userID string,
	role string,
	title *string,
	status *string,
	isStarred *bool,
	folderID **string,
) (*models.Document, error) {

	isAdmin, department, err := s.resolveScope(ctx, userID, role)
	if err != nil {
		return nil, fmt.Errorf("document service update: %w", err)
	}

	doc, err := s.repo.Update(
		ctx,
		docID,
		userID,
		isAdmin,
		department,
		title,
		status,
		isStarred,
		folderID,
	)
	if err != nil {
		return nil, fmt.Errorf("document service update: %w", err)
	}

	if doc == nil {
		return nil, utils.ErrNotFound
	}

	return doc, nil
}

// ==============================
// DELETE DOCUMENT
// ==============================
// Delete moves the document to Trash. The underlying file is intentionally
// left in storage — it's only removed once the document is permanently
// deleted from Trash (TrashService.Delete/Empty).
func (s *DocumentService) Delete(
	ctx context.Context,
	docID string,
	userID string,
	role string,
) error {

	doc, err := s.repo.Delete(ctx, docID, userID, role == "super_admin")
	if err != nil {
		return fmt.Errorf("document service delete: %w", err)
	}

	if doc == nil {
		return utils.ErrNotFound
	}

	return nil
}

// ==============================
// TOGGLE STAR
// ==============================
func (s *DocumentService) ToggleStar(
	ctx context.Context,
	docID string,
	userID string,
	role string,
) (bool, error) {

	isAdmin, department, err := s.resolveScope(ctx, userID, role)
	if err != nil {
		return false, fmt.Errorf("document service toggle star: %w", err)
	}

	isStarred, err := s.repo.ToggleStar(ctx, docID, userID, isAdmin, department)
	if err != nil {
		return false, fmt.Errorf("document service toggle star: %w", err)
	}

	return isStarred, nil
}

func (s *DocumentService) GetAllByFilter(
	ctx context.Context,
	userID string,
	role string,
	query models.DocumentQuery,
) ([]models.DocumentWithMeta, int, error) {

	isAdmin, department, err := s.resolveScope(ctx, userID, role)
	if err != nil {
		return nil, 0, fmt.Errorf("document service get all: %w", err)
	}

	docs, total, err := s.repo.GetByUserWithFilter(ctx, userID, isAdmin, department, query)
	if err != nil {
		return nil, 0, fmt.Errorf("document service get all: %w", err)
	}

	return docs, total, nil
}

// ==============================
// ADMIN: BROWSE DOCUMENTS BY DEPARTMENT
// ==============================
func (s *DocumentService) GetByDepartment(
	ctx context.Context,
	department string,
	page, limit int,
) ([]models.DocumentWithMeta, int, error) {

	if page <= 0 {
		page = 1
	}
	if limit <= 0 {
		limit = 20
	} else if limit > 200 {
		limit = 200
	}

	docs, total, err := s.repo.GetByDepartment(ctx, department, page, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("document service get by department: %w", err)
	}

	return docs, total, nil
}

// CountByDepartment powers the Departments admin page's stat cards.
func (s *DocumentService) CountByDepartment(ctx context.Context) (map[string]int, error) {
	counts, err := s.repo.CountByDepartment(ctx)
	if err != nil {
		return nil, fmt.Errorf("document service count by department: %w", err)
	}
	return counts, nil
}
