package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hotosm/scaleodm/testutil"
)

func TestCreateJob(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	job, err := store.CreateJob(
		ctx,
		"test-workflow-1",
		"test-project",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--fast-orthophoto"},
		"us-east-1",
		nil,
	)

	require.NoError(t, err)
	assert.NotNil(t, job)
	assert.Equal(t, "test-workflow-1", job.WorkflowName)
	assert.Equal(t, "test-project", job.ODMProjectID)
	assert.Equal(t, "s3://bucket/images/", job.ReadS3Path)
	assert.Equal(t, "s3://bucket/output/", job.WriteS3Path)
	assert.Equal(t, "us-east-1", job.S3Region)
	assert.Equal(t, JobQueued, job.JobStatus)
	assert.NotZero(t, job.ID)
	assert.False(t, job.CreatedAt.IsZero())
}

func TestGetJob(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	created, err := store.CreateJob(
		ctx,
		"test-workflow-2",
		"test-project",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--fast-orthophoto"},
		"us-east-1",
		nil,
	)
	require.NoError(t, err)

	job, err := store.GetJob(ctx, "test-workflow-2")
	require.NoError(t, err)
	require.NotNil(t, job)

	assert.Equal(t, created.ID, job.ID)
	assert.Equal(t, "test-workflow-2", job.WorkflowName)
	assert.Equal(t, "test-project", job.ODMProjectID)
}

func TestGetJob_NotFound(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	job, err := store.GetJob(ctx, "non-existent-workflow")
	require.NoError(t, err)
	assert.Nil(t, job)
}

func TestUpdateJobStatus(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	_, err := store.CreateJob(
		ctx,
		"test-workflow-3",
		"test-project",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--fast-orthophoto"},
		"us-east-1",
		nil,
	)
	require.NoError(t, err)

	workflowName := "test-workflow-3"

	err = store.UpdateJobStatus(ctx, workflowName, "running", nil)
	require.NoError(t, err)

	job, err := store.GetJob(ctx, workflowName)
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, JobRunning, job.JobStatus)
	assert.NotNil(t, job.StartedAt, "StartedAt should be set once running")
	assert.False(t, job.StartedAt.IsZero())

	err = store.UpdateJobStatus(ctx, workflowName, "completed", nil)
	require.NoError(t, err)

	job, err = store.GetJob(ctx, workflowName)
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, JobCompleted, job.JobStatus)
	assert.NotNil(t, job.CompletedAt, "CompletedAt should be set once completed")
	assert.False(t, job.CompletedAt.IsZero())
}

func TestUpdateJobStatus_WithError(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	_, err := store.CreateJob(
		ctx,
		"test-workflow-4",
		"test-project",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--fast-orthophoto"},
		"us-east-1",
		nil,
	)
	require.NoError(t, err)

	errorMsg := "Workflow failed: timeout"
	err = store.UpdateJobStatus(ctx, "test-workflow-4", "failed", &errorMsg)
	require.NoError(t, err)

	job, err := store.GetJob(ctx, "test-workflow-4")
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, JobFailed, job.JobStatus)
	assert.NotNil(t, job.ErrorMessage)
	assert.Equal(t, "Workflow failed: timeout", *job.ErrorMessage)
}

func TestMapArgoPhaseToJobStatus(t *testing.T) {
	tests := []struct {
		name     string
		phase    string
		expected JobStatus
	}{
		{"Pending", "Pending", JobQueued},
		{"Running", "Running", JobRunning},
		{"Succeeded", "Succeeded", JobCompleted},
		{"Failed", "Failed", JobFailed},
		{"Error", "Error", JobFailed},
		{"Unknown", "Unknown", JobQueued},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := MapArgoPhaseToJobStatus(tt.phase)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestJobStatusCanAdvanceTo(t *testing.T) {
	tests := []struct {
		name string
		src  JobStatus
		dst  JobStatus
		want bool
	}{
		{name: "queued to running", src: "queued", dst: "running", want: true},
		{name: "running to completed", src: "running", dst: "completed", want: true},
		{name: "running to failed", src: "running", dst: "failed", want: true},
		{name: "claimed to queued is not forward", src: "claimed", dst: "queued", want: false},
		{name: "running to queued is not forward", src: "running", dst: "queued", want: false},
		{name: "terminal to terminal is not forward", src: "failed", dst: "completed", want: false},
		{name: "same status is not forward", src: "running", dst: "running", want: false},
		{name: "non-canonical status is unknown", src: " Queued ", dst: JobRunning, want: false},
		{name: "unknown source", src: "unknown", dst: "running", want: false},
		{name: "unknown destination", src: "running", dst: "unknown", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.src.CanAdvanceTo(tt.dst))
		})
	}
}

func TestUpdateJobMetadata(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	_, err := store.CreateJob(
		ctx,
		"test-workflow-5",
		"test-project",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--fast-orthophoto"},
		"us-east-1",
		nil,
	)
	require.NoError(t, err)

	metadata := map[string]interface{}{
		"image_count": 10,
		"progress":    50,
		"node_name":   "test-node",
	}
	err = store.UpdateJobMetadata(ctx, "test-workflow-5", metadata)
	require.NoError(t, err)

	job, err := store.GetJob(ctx, "test-workflow-5")
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.NotNil(t, job.Metadata)
	assert.NotEmpty(t, job.Metadata)
}

func TestListJobs(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		_, createErr := store.CreateJob(
			ctx,
			fmt.Sprintf("test-workflow-%d", i),
			"test-project",
			"s3://bucket/images/",
			"s3://bucket/output/",
			[]string{"--fast-orthophoto"},
			"us-east-1",
			nil,
		)
		require.NoError(t, createErr)
	}

	jobs, err := store.ListJobs(ctx, "", "", 0, 0)
	require.NoError(t, err)

	// A limit caps the result count regardless of how many jobs exist.
	jobs, err = store.ListJobs(ctx, "", "", 3, 0)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(jobs), 3)
}

func TestListJobs_ByProjectID(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	_, err := store.CreateJob(
		ctx,
		"test-workflow-project1-1",
		"project-1",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--fast-orthophoto"},
		"us-east-1",
		nil,
	)
	require.NoError(t, err)

	_, err = store.CreateJob(
		ctx,
		"test-workflow-project1-2",
		"project-1",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--fast-orthophoto"},
		"us-east-1",
		nil,
	)
	require.NoError(t, err)

	_, err = store.CreateJob(
		ctx,
		"test-workflow-project2-1",
		"project-2",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--fast-orthophoto"},
		"us-east-1",
		nil,
	)
	require.NoError(t, err)

	jobs, err := store.ListJobs(ctx, "", "project-1", 0, 0)
	require.NoError(t, err)
	assert.Len(t, jobs, 2)
	for _, job := range jobs {
		assert.Equal(t, "project-1", job.ODMProjectID)
	}
}

func TestDeleteJob(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	_, err := store.CreateJob(
		ctx,
		"test-workflow-delete",
		"test-project",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--fast-orthophoto"},
		"us-east-1",
		nil,
	)
	require.NoError(t, err)

	err = store.DeleteJob(ctx, "test-workflow-delete")
	require.NoError(t, err)

	job, err := store.GetJob(ctx, "test-workflow-delete")
	require.NoError(t, err)
	assert.Nil(t, job)
}

func TestDeleteJob_NotFound(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	err := store.DeleteJob(ctx, "non-existent-workflow")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestMergeJobMetadata(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	_, err := store.CreateJob(
		ctx,
		"test-workflow-merge",
		"test-project",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--fast-orthophoto"},
		"us-east-1",
		nil,
	)
	require.NoError(t, err)

	err = store.UpdateJobMetadata(ctx, "test-workflow-merge", map[string]interface{}{"a": 1, "b": "keep"})
	require.NoError(t, err)

	err = store.MergeJobMetadata(ctx, "test-workflow-merge", map[string]interface{}{"a": 2, "c": true, "b": nil})
	require.NoError(t, err)

	job, err := store.GetJob(ctx, "test-workflow-merge")
	require.NoError(t, err)
	require.NotNil(t, job)
	var metaMap map[string]interface{}
	require.NoError(t, json.Unmarshal(job.Metadata, &metaMap))
	assert.Equal(t, float64(2), metaMap["a"])
	assert.Equal(t, true, metaMap["c"])
	_, hasB := metaMap["b"]
	assert.False(t, hasB)
}

func TestRestartJobMetadata_AtomicSwap(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()

	store := NewStore(db)
	ctx := context.Background()

	_, err := store.CreateJob(
		ctx,
		"test-workflow-old",
		"test-project",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--fast-orthophoto"},
		"us-east-1",
		nil,
	)
	require.NoError(t, err)
	require.NoError(t, store.UpdateJobMetadata(ctx, "test-workflow-old", map[string]interface{}{"s3_endpoint": "http://localhost:9000", "image_count": 10, "image_total_bytes": 2048}))

	err = store.RestartJobMetadata(
		ctx,
		"test-workflow-old",
		"test-workflow-new",
		"test-project",
		"s3://bucket/images/",
		"s3://bucket/output/",
		[]string{"--dsm"},
		"us-east-1",
		map[string]interface{}{"image_count": 12},
	)
	require.NoError(t, err)

	oldJob, err := store.GetJob(ctx, "test-workflow-old")
	require.NoError(t, err)
	assert.Nil(t, oldJob)

	newJob, err := store.GetJob(ctx, "test-workflow-new")
	require.NoError(t, err)
	require.NotNil(t, newJob)
	var metaMap map[string]interface{}
	require.NoError(t, json.Unmarshal(newJob.Metadata, &metaMap))
	assert.Equal(t, "http://localhost:9000", metaMap["s3_endpoint"])
	assert.Equal(t, float64(12), metaMap["image_count"])
	assert.Equal(t, float64(2048), metaMap["image_total_bytes"])
}

func TestListActiveJobs_IncludesOldJobsAndSkipsTerminal(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()
	store := NewStore(db)
	ctx := context.Background()

	for _, name := range []string{"old-running", "done"} {
		_, err := store.CreateJob(ctx, name, "project", "s3://bucket/in/", "s3://bucket/out/", nil, "us-east-1", nil)
		require.NoError(t, err)
	}
	require.NoError(t, store.UpdateJobStatus(ctx, "old-running", JobRunning, nil))
	require.NoError(t, store.UpdateJobStatus(ctx, "done", JobCompleted, nil))
	_, err := db.Pool.Exec(ctx, `UPDATE scaleodm_job_metadata SET created_at = NOW() - INTERVAL '30 days' WHERE workflow_name = 'old-running'`)
	require.NoError(t, err)

	jobs, err := store.ListActiveJobs(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, "old-running", jobs[0].WorkflowName)
}

func TestSecondsPerImage(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()
	store := NewStore(db)
	ctx := context.Background()

	rate, err := store.SecondsPerImage(ctx)
	require.NoError(t, err)
	assert.Zero(t, rate, "no history yet")

	// 100 images in 1000s and 300 images in 1000s => 2000s / 400 images.
	for name, images := range map[string]int{"small": 100, "large": 300} {
		_, err := store.CreateJob(ctx, name, "project", "s3://bucket/in/", "s3://bucket/out/", nil, "us-east-1", map[string]any{"image_count": images})
		require.NoError(t, err)
		require.NoError(t, store.UpdateJobStatus(ctx, name, JobCompleted, nil))
	}
	_, err = db.Pool.Exec(ctx, `UPDATE scaleodm_job_metadata SET started_at = completed_at - INTERVAL '1000 seconds'`)
	require.NoError(t, err)

	rate, err = store.SecondsPerImage(ctx)
	require.NoError(t, err)
	assert.InDelta(t, 5.0, rate, 0.001)
}

func TestFindActiveJobByWritePath(t *testing.T) {
	db, cleanup := testutil.TestDB(t)
	defer cleanup()
	store := NewStore(db)
	ctx := context.Background()

	for _, name := range []string{"done", "running"} {
		_, err := store.CreateJob(ctx, name, "project", "s3://bucket/in/", "s3://bucket/out/", nil, "us-east-1", nil)
		require.NoError(t, err)
	}
	require.NoError(t, store.UpdateJobStatus(ctx, "done", JobCompleted, nil))
	require.NoError(t, store.UpdateJobStatus(ctx, "running", JobRunning, nil))

	job, err := store.FindActiveJobByWritePath(ctx, "s3://bucket/out/")
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, "running", job.WorkflowName)
	assert.Equal(t, JobRunning, job.JobStatus)

	require.NoError(t, store.UpdateJobStatus(ctx, "running", JobFailed, nil))
	job, err = store.FindActiveJobByWritePath(ctx, "s3://bucket/out/")
	require.NoError(t, err)
	assert.Nil(t, job)

	job, err = store.FindActiveJobByWritePath(ctx, "s3://bucket/other/")
	require.NoError(t, err)
	assert.Nil(t, job)
}
