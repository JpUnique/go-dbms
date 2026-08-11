package service

import (
	"context"
	"fmt"

	"github.com/JpUnique/go-dbms/internal/models"
	"github.com/JpUnique/go-dbms/internal/repository"
	"github.com/JpUnique/go-dbms/internal/utils"
)

type FolderService struct {
	repo         *repository.FolderRepository
	documentRepo *repository.DocumentRepository
	documentSvc  *DocumentService
}

// constructor
func NewFolderService(repo *repository.FolderRepository, documentRepo *repository.DocumentRepository, documentSvc *DocumentService) *FolderService {
	return &FolderService{repo: repo, documentRepo: documentRepo, documentSvc: documentSvc}
}

// Limits for CopyRecursive — a folder copy is done synchronously (MinIO's
// server-side copy means no bytes flow through this process, so it's cheap
// enough at this scale). Past these, something has gone wrong or the tree
// is unexpectedly huge; fail fast rather than let one request run forever.
const (
	maxCopyDepth = 50
	maxCopyDocs  = 5000
)

func (s *FolderService) GetAllFolders(
	ctx context.Context,
	userID string,
	parentID string,
	limit int,
	offset int,
) ([]models.Folder, error) {

	folders, err := s.repo.GetAllFolders(ctx, userID, parentID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("folder service get all: %w", err)
	}

	return folders, nil
}
func (s *FolderService) GetByID(
	ctx context.Context,
	folderID string,
	userID string,
) (*models.Folder, error) {

	folder, err := s.repo.GetByID(ctx, folderID, userID)
	if err != nil {
		return nil, fmt.Errorf("folder service get by id: %w", err)
	}

	if folder == nil {
		return nil, utils.ErrNotFound
	}

	return folder, nil
}
func (s *FolderService) CreateFolder(
	ctx context.Context,
	userID string,
	name string,
	parentID *string,
	department *string,
) (*models.Folder, error) {

	// validate parent folder ownership
	if parentID != nil && *parentID != "" {

		parent, err := s.repo.GetByID(ctx, *parentID, userID)
		if err != nil {
			return nil, fmt.Errorf("folder service validate parent: %w", err)
		}

		if parent == nil {
			return nil, fmt.Errorf("invalid parent folder")
		}
	}

	folder := &models.Folder{
		Name:       name,
		OwnerID:    userID,
		ParentID:   parentID,
		Department: department,
	}

	err := s.repo.CreateFolder(ctx, folder)
	if err != nil {
		return nil, fmt.Errorf("folder service create: %w", err)
	}

	return folder, nil
}

func (s *FolderService) UpdateFolder(
	ctx context.Context,
	folderID string,
	userID string,
	name *string,
	parentID *string,
	department *string,
) (*models.Folder, error) {

	// ✅ prevent self-parenting
	if parentID != nil && *parentID == folderID {
		return nil, utils.ErrInvalidInput
	}

	// ✅ validate parent ownership
	if parentID != nil && *parentID != "" {

		parent, err := s.repo.GetByID(ctx, *parentID, userID)
		if err != nil {
			return nil, fmt.Errorf("folder service validate parent: %w", err)
		}

		if parent == nil {
			return nil, utils.ErrInvalidInput
		}
	}

	folder, err := s.repo.Update(
		ctx,
		folderID,
		userID,
		name,
		parentID,
		department,
	)
	if err != nil {
		return nil, fmt.Errorf("folder service update: %w", err)
	}

	if folder == nil {
		return nil, utils.ErrNotFound
	}

	return folder, nil
}

// ResolvePath walks path segments (e.g. ["ProjectX", "Sub"] from a dropped
// folder's relative path) left-to-right under rootParentID, creating any
// folder that doesn't already exist. Returns the ID of the deepest folder,
// or rootParentID unchanged if segments is empty (file sits directly in the
// upload's target folder). Safe to call concurrently from multiple requests —
// the actual dedupe guarantee comes from GetOrCreateByNameAndParent's
// ON CONFLICT upsert, not from anything in this method.
func (s *FolderService) ResolvePath(
	ctx context.Context,
	ownerID string,
	rootParentID *string,
	segments []string,
	department *string,
) (*string, error) {

	parentID := rootParentID

	for _, segment := range segments {
		if segment == "" {
			continue
		}

		folder, err := s.repo.GetOrCreateByNameAndParent(ctx, ownerID, parentID, segment, department)
		if err != nil {
			return nil, fmt.Errorf("folder service resolve path: %w", err)
		}

		parentID = &folder.ID
	}

	return parentID, nil
}

// CopyRecursive duplicates a folder, every document directly inside it, and
// every subfolder beneath it (recursively) into destParentID. Each document
// copy goes through DocumentService.Copy (MinIO server-side copy — no bytes
// through this process — plus its own RAG index entry), so the walk is done
// synchronously rather than via the upload_jobs queue; maxCopyDepth/
// maxCopyDocs exist so a runaway tree fails fast instead of hanging the
// request indefinitely.
func (s *FolderService) CopyRecursive(
	ctx context.Context,
	userID, role string,
	folderID string,
	destParentID *string,
) (*models.Folder, error) {

	src, err := s.repo.GetByID(ctx, folderID, userID)
	if err != nil {
		return nil, fmt.Errorf("folder service copy: %w", err)
	}
	if src == nil {
		return nil, utils.ErrNotFound
	}

	docCount := 0
	newRoot, err := s.copyFolderTree(ctx, userID, role, src, destParentID, true, 0, &docCount)
	if err != nil {
		return nil, err
	}

	return newRoot, nil
}

func (s *FolderService) copyFolderTree(
	ctx context.Context,
	userID, role string,
	src *models.Folder,
	destParentID *string,
	isTop bool,
	depth int,
	docCount *int,
) (*models.Folder, error) {

	if depth > maxCopyDepth {
		return nil, utils.ErrTooLarge
	}

	name := src.Name
	if isTop {
		name = name + " (copy)"
	}

	newFolder := &models.Folder{
		Name:       name,
		OwnerID:    userID,
		ParentID:   destParentID,
		Department: src.Department,
	}
	if err := s.repo.CreateFolder(ctx, newFolder); err != nil {
		return nil, fmt.Errorf("folder service copy: create folder: %w", err)
	}

	docs, err := s.documentRepo.GetAllByFolderID(ctx, src.ID)
	if err != nil {
		return nil, fmt.Errorf("folder service copy: list documents: %w", err)
	}

	for _, doc := range docs {
		(*docCount)++
		if *docCount > maxCopyDocs {
			return nil, utils.ErrTooLarge
		}
		if _, err := s.documentSvc.Copy(ctx, doc.ID, userID, role, &newFolder.ID); err != nil {
			return nil, fmt.Errorf("folder service copy: copy document %s: %w", doc.ID, err)
		}
	}

	subfolders, err := s.repo.GetAllFolders(ctx, userID, src.ID, 1000, 0)
	if err != nil {
		return nil, fmt.Errorf("folder service copy: list subfolders: %w", err)
	}

	for i := range subfolders {
		sub := subfolders[i]
		if _, err := s.copyFolderTree(ctx, userID, role, &sub, &newFolder.ID, false, depth+1, docCount); err != nil {
			return nil, err
		}
	}

	return newFolder, nil
}

func (s *FolderService) DeleteFolder(
	ctx context.Context,
	folderID string,
	userID string,
) error {

	exists, err := s.repo.Delete(ctx, folderID, userID)
	if err != nil {
		return fmt.Errorf("folder service delete: %w", err)
	}

	if !exists {
		return utils.ErrNotFound
	}

	return nil
}
