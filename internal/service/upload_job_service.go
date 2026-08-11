package service

import (
	"context"
	"fmt"

	"github.com/JpUnique/go-dbms/internal/models"
	"github.com/JpUnique/go-dbms/internal/repository"
	"github.com/JpUnique/go-dbms/internal/utils"
)

type UploadJobService struct {
	repo *repository.UploadJobRepository
}

func NewUploadJobService(repo *repository.UploadJobRepository) *UploadJobService {
	return &UploadJobService{repo: repo}
}

// EnqueueSingleUpload records one already-created document for background
// RAG indexing. Used by the single-file Upload handler in place of the old
// bare `go ragService.IndexDocument(...)` goroutine — this way the work
// survives a server restart instead of silently never happening.
func (s *UploadJobService) EnqueueSingleUpload(
	ctx context.Context,
	ownerID, documentID, fileName string,
	fileSize int64,
) (*models.UploadJob, error) {

	job := &models.UploadJob{
		OwnerID:    ownerID,
		Kind:       "single",
		Status:     "pending",
		TotalItems: 1,
	}

	if err := s.repo.CreateJob(ctx, job); err != nil {
		return nil, fmt.Errorf("upload job service enqueue single: %w", err)
	}

	_, err := s.repo.CreateItems(ctx, []models.UploadJobItem{
		{
			JobID:        job.ID,
			DocumentID:   &documentID,
			RelativePath: "",
			FileName:     fileName,
			FileSize:     fileSize,
			NeedsScan:    false,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("upload job service enqueue single: %w", err)
	}

	return job, nil
}

// CreateJobWithItems creates a job row plus all of its items in one call —
// used by the bulk/folder upload endpoint, where every file (successful or
// skipped-at-validation) needs a row for the client to see in job status.
func (s *UploadJobService) CreateJobWithItems(
	ctx context.Context,
	job *models.UploadJob,
	items []models.UploadJobItem,
) (*models.UploadJob, error) {

	job.TotalItems = len(items)

	if err := s.repo.CreateJob(ctx, job); err != nil {
		return nil, fmt.Errorf("upload job service create with items: %w", err)
	}

	for i := range items {
		items[i].JobID = job.ID
	}

	created, err := s.repo.CreateItems(ctx, items)
	if err != nil {
		return nil, fmt.Errorf("upload job service create with items: %w", err)
	}
	job.Items = created

	// Any item that landed 'skipped' at creation (failed validation/AV scan
	// before a document even existed) should count immediately rather than
	// wait for a worker that will never touch it.
	if err := s.repo.ReconcileJobStatus(ctx, job.ID); err != nil {
		return nil, fmt.Errorf("upload job service create with items: %w", err)
	}

	refreshed, err := s.repo.GetJob(ctx, job.ID, job.OwnerID, false)
	if err != nil {
		return nil, fmt.Errorf("upload job service create with items: %w", err)
	}

	return refreshed, nil
}

// GetJob returns a job (with its items) if the caller owns it or is an admin.
func (s *UploadJobService) GetJob(ctx context.Context, jobID, userID, role string) (*models.UploadJob, error) {

	job, err := s.repo.GetJob(ctx, jobID, userID, role == "super_admin")
	if err != nil {
		return nil, fmt.Errorf("upload job service get: %w", err)
	}

	if job == nil {
		return nil, utils.ErrNotFound
	}

	return job, nil
}

// ListJobs returns the caller's own jobs, most recent first.
func (s *UploadJobService) ListJobs(ctx context.Context, userID string, limit int) ([]models.UploadJob, error) {

	if limit <= 0 {
		limit = 20
	} else if limit > 100 {
		limit = 100
	}

	jobs, err := s.repo.ListJobsByOwner(ctx, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("upload job service list: %w", err)
	}

	return jobs, nil
}
