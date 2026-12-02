package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hotosm/scaleodm/app/db"
)

type JobMetadata struct {
	ID           int64           `json:"id"`
	WorkflowName string          `json:"workflow_name"`
	ODMProjectID string          `json:"odm_project_id"`
	ReadS3Path   string          `json:"read_s3_path"`
	WriteS3Path  string          `json:"write_s3_path"`
	ODMFlags     json.RawMessage `json:"odm_flags"`
	S3Region     string          `json:"s3_region"`
	JobStatus    JobStatus       `json:"job_status"`
	CreatedAt    time.Time       `json:"created_at"`
	StartedAt    *time.Time      `json:"started_at,omitempty"`
	CompletedAt  *time.Time      `json:"completed_at,omitempty"`
	ErrorMessage *string         `json:"error_message,omitempty"`
	// FailureDetails is a JSON array of per-failed-node summaries (one per
	// pod that hit a non-zero exit code). Populated by the reconciler when a
	// job transitions to "failed" so the diagnostic context survives Argo
	// workflow CR GC and log archive expiry.
	FailureDetails json.RawMessage `json:"failure_details,omitempty"`
	Metadata       json.RawMessage `json:"metadata,omitempty"`
}

type Store struct {
	db *db.DB
}

func NewStore(db *db.DB) *Store {
	return &Store{db: db}
}

// isDeadlockError checks if an error is a PostgreSQL deadlock error
func isDeadlockError(err error) bool {
	if err == nil {
		return false
	}
	errStr := err.Error()
	return strings.Contains(errStr, "deadlock") || strings.Contains(errStr, "40P01")
}

// retryOnDeadlock retries a function if it encounters a deadlock error
func retryOnDeadlock(ctx context.Context, maxRetries int, fn func() error) error {
	var lastErr error
	for i := 0; i < maxRetries; i++ {
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		if !isDeadlockError(lastErr) {
			return lastErr
		}
		// Wait before retrying (exponential backoff)
		waitTime := time.Duration(i+1) * 10 * time.Millisecond
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(waitTime):
		}
	}
	return lastErr
}

// CreateJob records a new job and its initial metadata in one insert.
func (s *Store) CreateJob(ctx context.Context, workflowName, projectID, readPath, writePath string, odmFlags []string, s3Region string, initialMetadata map[string]any) (*JobMetadata, error) {
	flagsJSON, err := json.Marshal(odmFlags)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal odm_flags: %w", err)
	}

	metadataJSON := []byte("{}")
	if len(initialMetadata) > 0 {
		metadataJSON, err = json.Marshal(initialMetadata)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal metadata: %w", err)
		}
	}

	query := `
		INSERT INTO scaleodm_job_metadata
		(workflow_name, odm_project_id, read_s3_path, write_s3_path, odm_flags, s3_region, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, workflow_name, odm_project_id, read_s3_path, write_s3_path,
		          odm_flags, s3_region, job_status, created_at
	`

	var job *JobMetadata
	err = retryOnDeadlock(ctx, 3, func() error {
		job = &JobMetadata{}
		scanErr := s.db.Pool.QueryRow(ctx, query, workflowName, projectID, readPath, writePath, flagsJSON, s3Region, metadataJSON).Scan(
			&job.ID, &job.WorkflowName, &job.ODMProjectID, &job.ReadS3Path,
			&job.WriteS3Path, &job.ODMFlags, &job.S3Region, &job.JobStatus, &job.CreatedAt,
		)
		if scanErr != nil {
			return scanErr
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create job metadata: %w", err)
	}

	return job, nil
}

// GetJob retrieves job metadata by workflow name
func (s *Store) GetJob(ctx context.Context, workflowName string) (*JobMetadata, error) {
	query := `
		SELECT id, workflow_name, odm_project_id, read_s3_path, write_s3_path,
		       odm_flags, s3_region, job_status, created_at, started_at, completed_at,
		       error_message, failure_details, metadata
		FROM scaleodm_job_metadata
		WHERE workflow_name = $1
	`

	job := &JobMetadata{}
	var startedAt, completedAt sql.NullTime
	var errorMsg sql.NullString
	var failureDetailsJSON, metadataJSON []byte

	err := s.db.Pool.QueryRow(ctx, query, workflowName).Scan(
		&job.ID, &job.WorkflowName, &job.ODMProjectID, &job.ReadS3Path,
		&job.WriteS3Path, &job.ODMFlags, &job.S3Region, &job.JobStatus,
		&job.CreatedAt, &startedAt, &completedAt, &errorMsg, &failureDetailsJSON, &metadataJSON,
	)

	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get job: %w", err)
	}

	if startedAt.Valid {
		job.StartedAt = &startedAt.Time
	}
	if completedAt.Valid {
		job.CompletedAt = &completedAt.Time
	}
	if errorMsg.Valid {
		job.ErrorMessage = &errorMsg.String
	}
	if len(failureDetailsJSON) > 0 {
		job.FailureDetails = failureDetailsJSON
	}
	if len(metadataJSON) > 0 {
		job.Metadata = metadataJSON
	}

	return job, nil
}

func (s *Store) UpdateJobStatus(ctx context.Context, workflowName string, status JobStatus, errorMsg *string) error {
	return s.updateJobStatus(ctx, workflowName, status, errorMsg, nil)
}

// UpdateJobStatusWithFailureDetails behaves like UpdateJobStatus but also
// writes per-failed-node JSON to the failure_details column. Used by the
// reconciler when a workflow transitions to a terminal failure state, so the
// diagnostic detail survives Argo workflow CR TTL and log archive expiry.
//
// Pass failureDetails == nil to leave the column unchanged (rather than
// clobbering it with NULL on subsequent status updates).
func (s *Store) UpdateJobStatusWithFailureDetails(ctx context.Context, workflowName string, status JobStatus, errorMsg *string, failureDetails json.RawMessage) error {
	return s.updateJobStatus(ctx, workflowName, status, errorMsg, failureDetails)
}

func (s *Store) updateJobStatus(ctx context.Context, workflowName string, status JobStatus, errorMsg *string, failureDetails json.RawMessage) error {
	// Conditional COALESCE on failure_details: only overwrite when the caller
	// passes a non-nil value. Successive "running -> running" status pings
	// must not clobber an earlier failure capture.
	query := `
		UPDATE scaleodm_job_metadata
		SET job_status = $2,
		    started_at = CASE
		        WHEN $2 = 'running' AND started_at IS NULL THEN NOW()
		        ELSE started_at
		    END,
		    completed_at = CASE
		        WHEN $2 IN ('completed', 'failed', 'canceled') AND completed_at IS NULL THEN NOW()
		        ELSE completed_at
		    END,
		    error_message = $3,
		    failure_details = COALESCE($4::jsonb, failure_details)
		WHERE workflow_name = $1
	`

	// Normalise the error message parameter so the driver always sees either a
	// concrete string or nil, not a pointer type.
	var errValue interface{}
	if errorMsg != nil {
		errValue = *errorMsg
	} else {
		errValue = nil
	}

	var failureValue interface{}
	if len(failureDetails) > 0 {
		failureValue = []byte(failureDetails)
	} else {
		failureValue = nil
	}

	result, err := s.db.Pool.Exec(ctx, query, workflowName, string(status), errValue, failureValue)
	if err != nil {
		return fmt.Errorf("failed to update job status: %w", err)
	}
	rowsAffected := result.RowsAffected()
	if rowsAffected == 0 {
		return fmt.Errorf("job not found: %s", workflowName)
	}
	return nil
}

// MetadataWebhookKey is the metadata key for the caller's webhook URL.
const MetadataWebhookKey = "webhook"

// MetadataWorkflowMissingFirstSeenKey records when a job's Argo workflow was
// first found missing, so the reconciler can apply a grace window.
const MetadataWorkflowMissingFirstSeenKey = "workflow_missing_first_seen_at"

const (
	StatusCodeQueued    = 10
	StatusCodeRunning   = 20
	StatusCodeFailed    = 30
	StatusCodeCompleted = 40
	StatusCodeCanceled  = 50
)

// JobStatus is a job's lifecycle state. The job_status CHECK constraint
// limits the column to these values.
type JobStatus string

const (
	JobQueued JobStatus = "queued"
	// JobClaimed is an internal queue state, reported to clients as queued.
	JobClaimed   JobStatus = "claimed"
	JobRunning   JobStatus = "running"
	JobCompleted JobStatus = "completed"
	JobFailed    JobStatus = "failed"
	JobCanceled  JobStatus = "canceled"
)

// jobStatusOrder ranks statuses so reconciliation never moves a job backwards.
var jobStatusOrder = map[JobStatus]int{
	JobQueued:    0,
	JobClaimed:   1,
	JobRunning:   2,
	JobCompleted: 3,
	JobFailed:    3,
	JobCanceled:  3,
}

func (s JobStatus) NodeODMCode() int {
	switch s {
	case JobCompleted:
		return StatusCodeCompleted
	case JobFailed:
		return StatusCodeFailed
	case JobCanceled:
		return StatusCodeCanceled
	case JobRunning:
		return StatusCodeRunning
	default:
		return StatusCodeQueued
	}
}

// Progress is a coarse 0-100 estimate for NodeODM clients.
func (s JobStatus) Progress() int {
	switch s {
	case JobRunning:
		return 50
	case JobCompleted:
		return 100
	default:
		return 0
	}
}

func (s JobStatus) IsTerminal() bool {
	return s == JobCompleted || s == JobFailed || s == JobCanceled
}

// CanAdvanceTo reports whether dst is strictly later than s.
func (s JobStatus) CanAdvanceTo(dst JobStatus) bool {
	src, srcOK := jobStatusOrder[s]
	next, dstOK := jobStatusOrder[dst]
	return srcOK && dstOK && next > src
}

func MapArgoPhaseToJobStatus(phase string) JobStatus {
	switch phase {
	case "Running":
		return JobRunning
	case "Succeeded":
		return JobCompleted
	case "Failed", "Error":
		return JobFailed
	default: // Pending or unknown
		return JobQueued
	}
}

// UpdateJobMetadata stores additional workflow metadata
func (s *Store) UpdateJobMetadata(ctx context.Context, workflowName string, metadata map[string]interface{}) error {
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("failed to marshal metadata: %w", err)
	}

	query := `
		UPDATE scaleodm_job_metadata
		SET metadata = $2
		WHERE workflow_name = $1
	`

	result, err := s.db.Pool.Exec(ctx, query, workflowName, metadataJSON)
	if err != nil {
		return fmt.Errorf("failed to update job metadata: %w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("job not found: %s", workflowName)
	}
	return nil
}

// MergeJobMetadata applies a patch onto existing metadata JSON for a workflow.
func (s *Store) MergeJobMetadata(ctx context.Context, workflowName string, patch map[string]interface{}) error {
	if len(patch) == 0 {
		return nil
	}

	return retryOnDeadlock(ctx, 3, func() error {
		tx, err := s.db.Pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)

		merged, err := s.mergeMetadataInTx(ctx, tx, workflowName, patch)
		if err != nil {
			return err
		}
		if !merged {
			return fmt.Errorf("job not found: %s", workflowName)
		}

		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return nil
	})
}

func (s *Store) mergeMetadataInTx(ctx context.Context, tx pgx.Tx, workflowName string, patch map[string]interface{}) (bool, error) {
	current := map[string]interface{}{}
	var metadataJSON []byte
	query := `SELECT metadata FROM scaleodm_job_metadata WHERE workflow_name = $1 FOR UPDATE`
	err := tx.QueryRow(ctx, query, workflowName).Scan(&metadataJSON)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	if len(metadataJSON) > 0 {
		if err := json.Unmarshal(metadataJSON, &current); err != nil {
			return false, fmt.Errorf("failed to decode existing metadata: %w", err)
		}
	}

	for key, value := range patch {
		if value == nil {
			delete(current, key)
			continue
		}
		current[key] = value
	}

	updatedJSON, err := json.Marshal(current)
	if err != nil {
		return false, fmt.Errorf("failed to encode merged metadata: %w", err)
	}

	updateQuery := `UPDATE scaleodm_job_metadata SET metadata = $2 WHERE workflow_name = $1`
	result, err := tx.Exec(ctx, updateQuery, workflowName, updatedJSON)
	if err != nil {
		return false, err
	}
	return result.RowsAffected() > 0, nil
}

// RestartJobMetadata atomically creates new metadata row, carries forward and patches
// metadata, and removes the old row in a single transaction.
func (s *Store) RestartJobMetadata(
	ctx context.Context,
	oldWorkflowName string,
	newWorkflowName string,
	projectID string,
	readPath string,
	writePath string,
	odmFlags []string,
	s3Region string,
	metadataPatch map[string]interface{},
) error {
	flagsJSON, err := json.Marshal(odmFlags)
	if err != nil {
		return fmt.Errorf("failed to marshal odm_flags: %w", err)
	}

	return retryOnDeadlock(ctx, 3, func() error {
		tx, err := s.db.Pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)

		mergedMetadata := map[string]interface{}{}
		var oldMetadataJSON []byte
		selectOldQuery := `SELECT metadata FROM scaleodm_job_metadata WHERE workflow_name = $1 FOR UPDATE`
		err = tx.QueryRow(ctx, selectOldQuery, oldWorkflowName).Scan(&oldMetadataJSON)
		if err == pgx.ErrNoRows {
			return fmt.Errorf("job not found: %s", oldWorkflowName)
		}
		if err != nil {
			return fmt.Errorf("failed to fetch old metadata: %w", err)
		}
		if len(oldMetadataJSON) > 0 {
			if err := json.Unmarshal(oldMetadataJSON, &mergedMetadata); err != nil {
				return fmt.Errorf("failed to decode old metadata: %w", err)
			}
		}
		for key, value := range metadataPatch {
			if value == nil {
				delete(mergedMetadata, key)
				continue
			}
			mergedMetadata[key] = value
		}
		newMetadataJSON, err := json.Marshal(mergedMetadata)
		if err != nil {
			return fmt.Errorf("failed to encode new metadata: %w", err)
		}

		insertQuery := `
			INSERT INTO scaleodm_job_metadata
			(workflow_name, odm_project_id, read_s3_path, write_s3_path, odm_flags, s3_region, metadata)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
		`
		if _, err := tx.Exec(ctx, insertQuery, newWorkflowName, projectID, readPath, writePath, flagsJSON, s3Region, newMetadataJSON); err != nil {
			return fmt.Errorf("failed to insert restarted job metadata: %w", err)
		}

		deleteQuery := `DELETE FROM scaleodm_job_metadata WHERE workflow_name = $1`
		deleteResult, err := tx.Exec(ctx, deleteQuery, oldWorkflowName)
		if err != nil {
			return fmt.Errorf("failed to delete old job metadata: %w", err)
		}
		if deleteResult.RowsAffected() == 0 {
			return fmt.Errorf("job not found: %s", oldWorkflowName)
		}

		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("failed to commit restart metadata transaction: %w", err)
		}
		return nil
	})
}

// ListJobs retrieves jobs with optional filters. A positive offset skips that
// many rows, enabling paginated listings.
func (s *Store) ListJobs(ctx context.Context, status, projectID string, limit, offset int) ([]*JobMetadata, error) {
	query := `
		SELECT id, workflow_name, odm_project_id, read_s3_path, write_s3_path,
		       odm_flags, s3_region, job_status, created_at, started_at, completed_at,
		       error_message, metadata
		FROM scaleodm_job_metadata
		WHERE 1=1
	`
	args := []interface{}{}
	argCount := 0

	if status != "" {
		argCount++
		query += fmt.Sprintf(" AND job_status = $%d", argCount)
		args = append(args, status)
	}

	if projectID != "" {
		argCount++
		query += fmt.Sprintf(" AND odm_project_id ILIKE $%d", argCount)
		args = append(args, "%"+projectID+"%")
	}

	query += " ORDER BY created_at DESC"

	if limit > 0 {
		argCount++
		query += fmt.Sprintf(" LIMIT $%d", argCount)
		args = append(args, limit)
	}

	if offset > 0 {
		argCount++
		query += fmt.Sprintf(" OFFSET $%d", argCount)
		args = append(args, offset)
	}

	rows, err := s.db.Pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list jobs: %w", err)
	}
	defer rows.Close()

	jobs := []*JobMetadata{}
	for rows.Next() {
		job := &JobMetadata{}
		var startedAt, completedAt sql.NullTime
		var errorMsg sql.NullString
		var metadataJSON []byte

		err := rows.Scan(
			&job.ID, &job.WorkflowName, &job.ODMProjectID, &job.ReadS3Path,
			&job.WriteS3Path, &job.ODMFlags, &job.S3Region, &job.JobStatus,
			&job.CreatedAt, &startedAt, &completedAt, &errorMsg, &metadataJSON,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan job: %w", err)
		}

		if startedAt.Valid {
			job.StartedAt = &startedAt.Time
		}
		if completedAt.Valid {
			job.CompletedAt = &completedAt.Time
		}
		if errorMsg.Valid {
			job.ErrorMessage = &errorMsg.String
		}
		if len(metadataJSON) > 0 {
			job.Metadata = metadataJSON
		}

		jobs = append(jobs, job)
	}

	return jobs, nil
}

// ListActiveJobs returns every job not yet in a terminal state.
func (s *Store) ListActiveJobs(ctx context.Context) ([]*JobMetadata, error) {
	query := `
		SELECT id, workflow_name, odm_project_id, read_s3_path, write_s3_path,
		       odm_flags, s3_region, job_status, created_at, started_at, completed_at,
		       error_message, metadata
		FROM scaleodm_job_metadata
		WHERE job_status NOT IN ('completed', 'failed', 'canceled')
		ORDER BY created_at DESC
	`
	rows, err := s.db.Pool.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to list active jobs: %w", err)
	}
	defer rows.Close()

	jobs := []*JobMetadata{}
	for rows.Next() {
		job := &JobMetadata{}
		var startedAt, completedAt sql.NullTime
		var errorMsg sql.NullString
		var metadataJSON []byte

		err := rows.Scan(
			&job.ID, &job.WorkflowName, &job.ODMProjectID, &job.ReadS3Path,
			&job.WriteS3Path, &job.ODMFlags, &job.S3Region, &job.JobStatus,
			&job.CreatedAt, &startedAt, &completedAt, &errorMsg, &metadataJSON,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan job: %w", err)
		}

		if startedAt.Valid {
			job.StartedAt = &startedAt.Time
		}
		if completedAt.Valid {
			job.CompletedAt = &completedAt.Time
		}
		if errorMsg.Valid {
			job.ErrorMessage = &errorMsg.String
		}
		if len(metadataJSON) > 0 {
			job.Metadata = metadataJSON
		}

		jobs = append(jobs, job)
	}

	return jobs, nil
}

const estimateSampleSize = 50

// SecondsPerImage averages recent completed jobs, or returns 0 with no history.
func (s *Store) SecondsPerImage(ctx context.Context) (float64, error) {
	query := `
		SELECT COALESCE(SUM(EXTRACT(EPOCH FROM completed_at - started_at))
		       / NULLIF(SUM((metadata->>'image_count')::int), 0), 0)::float8
		FROM (
			SELECT started_at, completed_at, metadata
			FROM scaleodm_job_metadata
			WHERE job_status = 'completed'
			  AND started_at IS NOT NULL
			  AND (metadata->>'image_count')::int > 0
			ORDER BY completed_at DESC
			LIMIT $1
		) recent
	`
	var rate float64
	if err := s.db.Pool.QueryRow(ctx, query, estimateSampleSize).Scan(&rate); err != nil {
		return 0, fmt.Errorf("failed to compute seconds per image: %w", err)
	}
	return rate, nil
}

// FindActiveJobByWritePath returns the newest unfinished job for writePath, or nil.
func (s *Store) FindActiveJobByWritePath(ctx context.Context, writePath string) (*JobMetadata, error) {
	query := `
		SELECT workflow_name, job_status
		FROM scaleodm_job_metadata
		WHERE write_s3_path = $1
		  AND job_status NOT IN ('completed', 'failed', 'canceled')
		ORDER BY created_at DESC
		LIMIT 1
	`
	job := &JobMetadata{}
	err := s.db.Pool.QueryRow(ctx, query, writePath).Scan(&job.WorkflowName, &job.JobStatus)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find active job: %w", err)
	}
	return job, nil
}

// DeleteJob removes job metadata
func (s *Store) DeleteJob(ctx context.Context, workflowName string) error {
	query := `DELETE FROM scaleodm_job_metadata WHERE workflow_name = $1`
	result, err := s.db.Pool.Exec(ctx, query, workflowName)
	if err != nil {
		return fmt.Errorf("failed to delete job: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("job not found")
	}

	return nil
}
