// Package worker runs the durable, Postgres-backed background processing
// for uploads: big-file antivirus scans and RAG chunk+embed indexing. Both
// are deferred out of the upload request so a client sees its files listed
// immediately, and both survive a server restart because progress lives in
// the upload_jobs/upload_job_items tables rather than in-process state.
package worker

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JpUnique/go-dbms/internal/models"
	"github.com/JpUnique/go-dbms/internal/repository"
	"github.com/JpUnique/go-dbms/internal/service"
	"github.com/JpUnique/go-dbms/internal/storage"
	"github.com/JpUnique/go-dbms/internal/utils"
)

type UploadWorkerPool struct {
	jobRepo      *repository.UploadJobRepository
	documentRepo *repository.DocumentRepository
	ragService   *service.RAGService

	numWorkers      int
	pollInterval    time.Duration
	maxAttempts     int
	stuckTimeoutMin int

	wg sync.WaitGroup
}

func NewUploadWorkerPool(
	jobRepo *repository.UploadJobRepository,
	documentRepo *repository.DocumentRepository,
	ragService *service.RAGService,
) *UploadWorkerPool {

	return &UploadWorkerPool{
		jobRepo:         jobRepo,
		documentRepo:    documentRepo,
		ragService:      ragService,
		numWorkers:      envInt("UPLOAD_WORKERS", 4),
		pollInterval:    time.Duration(envInt("UPLOAD_WORKER_POLL_INTERVAL_MS", 1000)) * time.Millisecond,
		maxAttempts:     envInt("UPLOAD_JOB_MAX_ATTEMPTS", 3),
		stuckTimeoutMin: envInt("UPLOAD_JOB_STUCK_TIMEOUT_MIN", 10),
	}
}

// RecoverOrphaned resets items left 'processing' by a crashed/killed worker
// back to 'pending'. Call once at startup before Start, and it's also run
// periodically by the sweeper started inside Start.
func (p *UploadWorkerPool) RecoverOrphaned(ctx context.Context) {
	n, err := p.jobRepo.RecoverOrphaned(ctx, p.stuckTimeoutMin)
	if err != nil {
		log.Printf("upload worker: recover orphaned: %v", err)
		return
	}
	if n > 0 {
		log.Printf("upload worker: recovered %d orphaned item(s)", n)
	}
}

// Start launches the worker goroutines plus a periodic orphan-recovery
// sweeper. Workers check ctx.Done() between items (not mid-item), so the
// current item finishes inside the caller's graceful-shutdown window.
func (p *UploadWorkerPool) Start(ctx context.Context) {
	for i := 0; i < p.numWorkers; i++ {
		p.wg.Add(1)
		go p.runWorker(ctx)
	}

	p.wg.Add(1)
	go p.runSweeper(ctx)
}

// Wait blocks until every worker/sweeper goroutine has exited. Call after
// cancelling the context passed to Start, as part of graceful shutdown.
func (p *UploadWorkerPool) Wait() {
	p.wg.Wait()
}

func (p *UploadWorkerPool) runSweeper(ctx context.Context) {
	defer p.wg.Done()

	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.RecoverOrphaned(ctx)
		}
	}
}

func (p *UploadWorkerPool) runWorker(ctx context.Context) {
	defer p.wg.Done()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		items, err := p.jobRepo.ClaimNextItems(ctx, 1)
		if err != nil {
			log.Printf("upload worker: claim: %v", err)
			time.Sleep(p.pollInterval)
			continue
		}

		if len(items) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(p.pollInterval):
			}
			continue
		}

		for _, item := range items {
			p.process(ctx, item)
		}
	}
}

func (p *UploadWorkerPool) process(ctx context.Context, item models.ClaimedItem) {

	if item.DocumentID == nil {
		if err := p.jobRepo.MarkItemFailed(ctx, item.ID, item.JobID, "missing document reference"); err != nil {
			log.Printf("upload worker: mark failed: %v", err)
		}
		return
	}

	doc, err := p.documentRepo.GetByIDInternal(ctx, *item.DocumentID)
	if err != nil {
		p.retryOrFail(ctx, item, fmt.Sprintf("load document: %v", err))
		return
	}
	if doc == nil {
		// Document was removed before processing reached it — nothing left
		// to index, and that's not this item's fault.
		if err := p.jobRepo.MarkItemDone(ctx, item.ID, item.JobID); err != nil {
			log.Printf("upload worker: mark done: %v", err)
		}
		return
	}

	data, _, err := storage.GetFileBytes(doc.OwnerID, doc.FileKey)
	if err != nil {
		p.retryOrFail(ctx, item, fmt.Sprintf("fetch file: %v", err))
		return
	}

	if item.NeedsScan {
		if clamdAddr := os.Getenv("CLAMAV_URL"); clamdAddr != "" {
			if scanErr := utils.ScanClamAV(clamdAddr, data); scanErr != nil {
				required := os.Getenv("CLAMAV_REQUIRED") == "true"
				isThreat := strings.Contains(scanErr.Error(), "threat detected")
				if required || isThreat {
					p.quarantine(ctx, item, doc, scanErr)
					return
				}
				log.Printf("upload worker: clamd unreachable for item %s, allowing (not required): %v", item.ID, scanErr)
			}
		}
	}

	fileExt := ""
	if i := strings.LastIndex(doc.FileName, "."); i != -1 {
		fileExt = doc.FileName[i+1:]
	}

	if err := p.ragService.IndexDocumentSync(ctx, doc.ID, fileExt, data); err != nil {
		p.retryOrFail(ctx, item, fmt.Sprintf("rag index: %v", err))
		return
	}

	if err := p.jobRepo.MarkItemDone(ctx, item.ID, item.JobID); err != nil {
		log.Printf("upload worker: mark done: %v", err)
	}
}

func (p *UploadWorkerPool) retryOrFail(ctx context.Context, item models.ClaimedItem, errMsg string) {
	if item.Attempts >= p.maxAttempts {
		if err := p.jobRepo.MarkItemFailed(ctx, item.ID, item.JobID, errMsg); err != nil {
			log.Printf("upload worker: mark failed: %v", err)
		}
		return
	}
	if err := p.jobRepo.RequeueItem(ctx, item.ID, errMsg); err != nil {
		log.Printf("upload worker: requeue: %v", err)
	}
}

// quarantine handles a deferred AV scan turning up a threat (or clamd being
// unreachable while required): the document is trashed and its bytes purged
// from MinIO immediately, rather than leaving an infected file downloadable
// until someone empties Trash.
func (p *UploadWorkerPool) quarantine(ctx context.Context, item models.ClaimedItem, doc *models.Document, scanErr error) {
	if _, err := p.documentRepo.Delete(ctx, doc.ID, doc.OwnerID, true); err != nil {
		log.Printf("upload worker: quarantine trash: %v", err)
	}
	if err := storage.Delete(doc.OwnerID, doc.FileKey); err != nil {
		log.Printf("upload worker: quarantine purge: %v", err)
	}
	if err := p.jobRepo.MarkItemFailed(ctx, item.ID, item.JobID, "rejected: "+scanErr.Error()); err != nil {
		log.Printf("upload worker: mark failed after quarantine: %v", err)
	}
}

func envInt(key string, fallback int) int {
	val := os.Getenv(key)
	if val == "" {
		return fallback
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return fallback
	}
	return n
}
