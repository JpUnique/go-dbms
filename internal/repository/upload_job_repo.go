package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/JpUnique/go-dbms/internal/models"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type UploadJobRepository struct {
	db *pgxpool.Pool
}

func NewUploadJobRepository(db *pgxpool.Pool) *UploadJobRepository {
	return &UploadJobRepository{db: db}
}

// ==============================
// CREATE JOB
// ==============================
func (r *UploadJobRepository) CreateJob(ctx context.Context, job *models.UploadJob) error {

	query := `
    INSERT INTO upload_jobs (owner_id, kind, status, total_items, root_folder_id, label)
    VALUES ($1, $2, $3, $4, $5, $6)
    RETURNING id, status, created_at, updated_at
    `

	err := r.db.QueryRow(ctx, query,
		job.OwnerID,
		job.Kind,
		job.Status,
		job.TotalItems,
		job.RootFolder,
		job.Label,
	).Scan(
		&job.ID,
		&job.Status,
		&job.CreatedAt,
		&job.UpdatedAt,
	)

	if err != nil {
		return fmt.Errorf("upload job repo create job: %w", err)
	}

	return nil
}

// ==============================
// CREATE ITEMS (batch)
// ==============================
func (r *UploadJobRepository) CreateItems(ctx context.Context, items []models.UploadJobItem) ([]models.UploadJobItem, error) {

	if len(items) == 0 {
		return nil, nil
	}

	valueStrings := make([]string, 0, len(items))
	args := make([]interface{}, 0, len(items)*9)

	for i, item := range items {
		status := item.Status
		if status == "" {
			status = "pending"
		}

		base := i * 9
		valueStrings = append(valueStrings, fmt.Sprintf("($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d)",
			base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8, base+9))
		args = append(args,
			item.JobID,
			item.DocumentID,
			item.RelativePath,
			item.FileName,
			item.FileSize,
			item.ContentType,
			item.NeedsScan,
			status,
			item.LastError,
		)
	}

	query := fmt.Sprintf(`
    INSERT INTO upload_job_items (job_id, document_id, relative_path, file_name, file_size, content_type, needs_scan, status, last_error)
    VALUES %s
    RETURNING id, job_id, document_id, relative_path, file_name, file_size, content_type, needs_scan, status, attempts, created_at, updated_at
    `, strings.Join(valueStrings, ", "))

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("upload job repo create items: %w", err)
	}
	defer rows.Close()

	var created []models.UploadJobItem
	for rows.Next() {
		var it models.UploadJobItem
		if err := rows.Scan(
			&it.ID, &it.JobID, &it.DocumentID, &it.RelativePath, &it.FileName,
			&it.FileSize, &it.ContentType, &it.NeedsScan, &it.Status, &it.Attempts,
			&it.CreatedAt, &it.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("upload job repo create items scan: %w", err)
		}
		created = append(created, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("upload job repo create items rows: %w", err)
	}

	return created, nil
}

// ==============================
// CLAIM NEXT ITEMS (worker pool)
// ==============================
// SKIP LOCKED lets multiple worker goroutines/processes race this query
// concurrently without blocking each other or double-claiming a row.
func (r *UploadJobRepository) ClaimNextItems(ctx context.Context, limit int) ([]models.ClaimedItem, error) {

	query := `
    UPDATE upload_job_items
    SET status = 'processing', claimed_at = NOW(), attempts = attempts + 1
    WHERE id IN (
        SELECT id FROM upload_job_items
        WHERE status = 'pending'
        ORDER BY created_at
        FOR UPDATE SKIP LOCKED
        LIMIT $1
    )
    RETURNING id, job_id, document_id, relative_path, file_name, needs_scan, attempts
    `

	rows, err := r.db.Query(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("upload job repo claim: %w", err)
	}
	defer rows.Close()

	var claimed []models.ClaimedItem
	for rows.Next() {
		var it models.ClaimedItem
		if err := rows.Scan(&it.ID, &it.JobID, &it.DocumentID, &it.RelativePath, &it.FileName, &it.NeedsScan, &it.Attempts); err != nil {
			return nil, fmt.Errorf("upload job repo claim scan: %w", err)
		}
		claimed = append(claimed, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("upload job repo claim rows: %w", err)
	}

	return claimed, nil
}

// ==============================
// MARK ITEM DONE / FAILED / REQUEUE
// ==============================
func (r *UploadJobRepository) MarkItemDone(ctx context.Context, itemID, jobID string) error {

	if _, err := r.db.Exec(ctx, `UPDATE upload_job_items SET status = 'done' WHERE id = $1`, itemID); err != nil {
		return fmt.Errorf("upload job repo mark done: %w", err)
	}

	return r.ReconcileJobStatus(ctx, jobID)
}

// MarkItemFailed marks an item permanently failed (attempts exhausted or a
// non-retryable error). The job's aggregate status is recomputed afterward.
func (r *UploadJobRepository) MarkItemFailed(ctx context.Context, itemID, jobID, errMsg string) error {

	if _, err := r.db.Exec(ctx,
		`UPDATE upload_job_items SET status = 'failed', last_error = $2 WHERE id = $1`,
		itemID, errMsg,
	); err != nil {
		return fmt.Errorf("upload job repo mark failed: %w", err)
	}

	return r.ReconcileJobStatus(ctx, jobID)
}

// RequeueItem puts a claimed item back to pending for another attempt. The
// job stays 'processing' so no reconcile is needed here.
func (r *UploadJobRepository) RequeueItem(ctx context.Context, itemID, errMsg string) error {

	_, err := r.db.Exec(ctx,
		`UPDATE upload_job_items SET status = 'pending', claimed_at = NULL, last_error = $2 WHERE id = $1`,
		itemID, errMsg,
	)
	if err != nil {
		return fmt.Errorf("upload job repo requeue: %w", err)
	}

	return nil
}

// ==============================
// RECONCILE JOB STATUS
// ==============================
// Recomputes a job's completed/failed counts and overall status from its
// items. Called after every item transition rather than trying to keep the
// aggregate in sync incrementally, since a crash-recovered item can revert
// from 'processing' back to 'pending', which would desync a running counter.
func (r *UploadJobRepository) ReconcileJobStatus(ctx context.Context, jobID string) error {

	var completed, failed, pending, processing int

	err := r.db.QueryRow(ctx, `
    SELECT
        COUNT(*) FILTER (WHERE status = 'done'),
        COUNT(*) FILTER (WHERE status IN ('failed', 'skipped')),
        COUNT(*) FILTER (WHERE status = 'pending'),
        COUNT(*) FILTER (WHERE status = 'processing')
    FROM upload_job_items
    WHERE job_id = $1
    `, jobID).Scan(&completed, &failed, &pending, &processing)

	if err != nil {
		return fmt.Errorf("upload job repo reconcile count: %w", err)
	}

	status := "processing"
	var completedAt *time.Time

	if pending == 0 && processing == 0 {
		now := time.Now()
		completedAt = &now
		switch {
		case failed == 0:
			status = "completed"
		case completed > 0:
			status = "completed_with_errors"
		default:
			status = "failed"
		}
	}

	_, err = r.db.Exec(ctx, `
    UPDATE upload_jobs
    SET completed_items = $1,
        failed_items = $2,
        status = $3,
        started_at = COALESCE(started_at, NOW()),
        completed_at = $4
    WHERE id = $5
    `, completed, failed, status, completedAt, jobID)

	if err != nil {
		return fmt.Errorf("upload job repo reconcile update: %w", err)
	}

	return nil
}

// ==============================
// RECOVER ORPHANED ITEMS (crash recovery)
// ==============================
// Any item still 'processing' after stuckTimeoutMin either belonged to a
// worker that crashed mid-item or a process that was killed outright — in
// both cases nothing will ever mark it done, so it's put back to pending.
func (r *UploadJobRepository) RecoverOrphaned(ctx context.Context, stuckTimeoutMin int) (int64, error) {

	cmdTag, err := r.db.Exec(ctx, `
    UPDATE upload_job_items
    SET status = 'pending', claimed_at = NULL
    WHERE status = 'processing' AND claimed_at < NOW() - make_interval(mins => $1)
    `, stuckTimeoutMin)

	if err != nil {
		return 0, fmt.Errorf("upload job repo recover orphaned: %w", err)
	}

	return cmdTag.RowsAffected(), nil
}

// ==============================
// GET JOB (+ items)
// ==============================
func (r *UploadJobRepository) GetJob(ctx context.Context, jobID, ownerID string, isAdmin bool) (*models.UploadJob, error) {

	query := `
    SELECT id, owner_id, kind, status, total_items, completed_items, failed_items,
           root_folder_id, label, created_at, updated_at, started_at, completed_at
    FROM upload_jobs
    WHERE id = $1
    `
	args := []interface{}{jobID}

	if !isAdmin {
		query += " AND owner_id = $2"
		args = append(args, ownerID)
	}

	job := &models.UploadJob{}

	err := r.db.QueryRow(ctx, query, args...).Scan(
		&job.ID, &job.OwnerID, &job.Kind, &job.Status,
		&job.TotalItems, &job.CompletedItems, &job.FailedItems,
		&job.RootFolder, &job.Label,
		&job.CreatedAt, &job.UpdatedAt, &job.StartedAt, &job.CompletedAt,
	)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("upload job repo get job: %w", err)
	}

	items, err := r.getItemsByJob(ctx, job.ID)
	if err != nil {
		return nil, err
	}
	job.Items = items

	return job, nil
}

func (r *UploadJobRepository) getItemsByJob(ctx context.Context, jobID string) ([]models.UploadJobItem, error) {

	rows, err := r.db.Query(ctx, `
    SELECT id, job_id, document_id, relative_path, file_name, file_size, content_type,
           needs_scan, status, attempts, last_error, created_at, updated_at
    FROM upload_job_items
    WHERE job_id = $1
    ORDER BY created_at
    `, jobID)
	if err != nil {
		return nil, fmt.Errorf("upload job repo get items: %w", err)
	}
	defer rows.Close()

	var items []models.UploadJobItem
	for rows.Next() {
		var it models.UploadJobItem
		if err := rows.Scan(
			&it.ID, &it.JobID, &it.DocumentID, &it.RelativePath, &it.FileName, &it.FileSize,
			&it.ContentType, &it.NeedsScan, &it.Status, &it.Attempts, &it.LastError,
			&it.CreatedAt, &it.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("upload job repo get items scan: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("upload job repo get items rows: %w", err)
	}

	return items, nil
}

// ==============================
// LIST JOBS BY OWNER
// ==============================
func (r *UploadJobRepository) ListJobsByOwner(ctx context.Context, ownerID string, limit int) ([]models.UploadJob, error) {

	rows, err := r.db.Query(ctx, `
    SELECT id, owner_id, kind, status, total_items, completed_items, failed_items,
           root_folder_id, label, created_at, updated_at, started_at, completed_at
    FROM upload_jobs
    WHERE owner_id = $1
    ORDER BY created_at DESC
    LIMIT $2
    `, ownerID, limit)
	if err != nil {
		return nil, fmt.Errorf("upload job repo list: %w", err)
	}
	defer rows.Close()

	var jobs []models.UploadJob
	for rows.Next() {
		var j models.UploadJob
		if err := rows.Scan(
			&j.ID, &j.OwnerID, &j.Kind, &j.Status,
			&j.TotalItems, &j.CompletedItems, &j.FailedItems,
			&j.RootFolder, &j.Label,
			&j.CreatedAt, &j.UpdatedAt, &j.StartedAt, &j.CompletedAt,
		); err != nil {
			return nil, fmt.Errorf("upload job repo list scan: %w", err)
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("upload job repo list rows: %w", err)
	}

	return jobs, nil
}
