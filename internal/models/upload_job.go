package models

import "time"

type UploadJob struct {
	ID         string  `json:"id"`
	OwnerID    string  `json:"owner_id"`
	Kind       string  `json:"kind"`
	Status     string  `json:"status"`
	RootFolder *string `json:"root_folder_id,omitempty"`
	Label      *string `json:"label,omitempty"`

	TotalItems     int `json:"total_items"`
	CompletedItems int `json:"completed_items"`
	FailedItems    int `json:"failed_items"`

	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`

	// populated only when fetching a single job with its items
	Items []UploadJobItem `json:"items,omitempty"`
}

type UploadJobItem struct {
	ID           string  `json:"id"`
	JobID        string  `json:"job_id"`
	DocumentID   *string `json:"document_id,omitempty"`
	RelativePath string  `json:"relative_path"`
	FileName     string  `json:"file_name"`
	FileSize     int64   `json:"file_size"`
	ContentType  *string `json:"content_type,omitempty"`
	NeedsScan    bool    `json:"needs_scan"`
	Status       string  `json:"status"`
	Attempts     int     `json:"attempts"`
	LastError    *string `json:"last_error,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ClaimedItem is the shape returned by ClaimNextItems — just what a worker
// needs to go fetch the file back out of MinIO and process it.
type ClaimedItem struct {
	ID           string
	JobID        string
	DocumentID   *string
	RelativePath string
	FileName     string
	NeedsScan    bool
	Attempts     int
}
