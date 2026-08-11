package service

import (
	"context"
	"fmt"

	"github.com/JpUnique/go-dbms/internal/models"
	"github.com/JpUnique/go-dbms/internal/repository"
)

type BulkService struct {
	repo            *repository.BulkRepository
	folderRepo      *repository.FolderRepository
	documentService *DocumentService
}

func NewBulkService(repo *repository.BulkRepository, folderRepo *repository.FolderRepository, documentService *DocumentService) *BulkService {
	return &BulkService{
		repo:            repo,
		folderRepo:      folderRepo,
		documentService: documentService,
	}
}

func (s *BulkService) Delete(ctx context.Context, userID string, ids []string) (int, error) {
	return s.repo.Delete(ctx, userID, ids)
}

func (s *BulkService) Archive(ctx context.Context, userID string, ids []string) (int, error) {
	return s.repo.Archive(ctx, userID, ids)
}

func (s *BulkService) Move(ctx context.Context, userID string, ids []string, folderID *string) (int, error) {

	if folderID != nil {
		folder, err := s.folderRepo.GetByID(ctx, *folderID, userID)
		if err != nil || folder == nil {
			return 0, fmt.Errorf("invalid folder")
		}
	}

	return s.repo.Move(ctx, userID, ids, folderID)
}

// Copy duplicates each document into a brand-new document owned by the
// caller. Unlike Move/Archive/Delete this can't be a single SQL statement —
// each copy round-trips MinIO's server-side copy — so it loops calling
// DocumentService.Copy per id rather than delegating to BulkRepository, and
// deliberately isn't wrapped in one DB transaction for the whole batch:
// holding a transaction open across N MinIO round-trips risks long lock
// hold times, so each copy commits independently.
func (s *BulkService) Copy(
	ctx context.Context,
	userID, role string,
	ids []string,
	destFolderID *string,
) ([]*models.Document, []string, error) {

	var copied []*models.Document
	var failedIDs []string

	for _, id := range ids {
		doc, err := s.documentService.Copy(ctx, id, userID, role, destFolderID)
		if err != nil {
			failedIDs = append(failedIDs, id)
			continue
		}
		copied = append(copied, doc)
	}

	return copied, failedIDs, nil
}

func (s *BulkService) Update(
	ctx context.Context,
	userID string,
	ids []string,
	status *string,
	department *string,
) (int, error) {

	return s.repo.Update(ctx, userID, ids, status, department)
}
