package ui

import (
	"testing"
	"time"

	"github.com/hotosm/scaleodm/app/meta"
)

func TestTaskSummaryCanceledBeforeStart(t *testing.T) {
	completedAt := time.Now()
	job := &meta.JobMetadata{
		WorkflowName: "wf-1",
		JobStatus:    meta.JobCanceled,
		CompletedAt:  &completedAt,
	}

	summary := toTaskSummary(job, time.Now(), 0)

	if summary.CompletedAt == "" {
		t.Error("CompletedAt is empty, want formatted time")
	}
	if summary.RunDuration != "" {
		t.Errorf("RunDuration = %q, want empty", summary.RunDuration)
	}
}

func TestQueueSummarySpreadsWorkOverParallelSlots(t *testing.T) {
	now := time.Now()
	startedAt := now.Add(-30 * time.Minute)
	// At 1 min per image: 60, 60, 90 and 0 (overrun) min left.
	active := []*meta.JobMetadata{
		{JobStatus: meta.JobQueued, Metadata: []byte(`{"image_count": 60}`)},
		{JobStatus: meta.JobQueued, Metadata: []byte(`{"image_count": 60}`)},
		{JobStatus: meta.JobRunning, StartedAt: &startedAt, Metadata: []byte(`{"image_count": 120}`)},
		{JobStatus: meta.JobRunning, StartedAt: &startedAt, Metadata: []byte(`{"image_count": 10}`)},
	}

	tests := []struct {
		parallelism int
		want        string
	}{
		{parallelism: 1, want: "3 h 30 min"},
		{parallelism: 2, want: "2 h 0 min"},
		{parallelism: 10, want: "1 h 30 min"},
		{parallelism: 0, want: "1 h 30 min"},
	}
	for _, tt := range tests {
		got := toQueueSummary(active, 60, tt.parallelism, now).Remaining
		if got != tt.want {
			t.Errorf("parallelism %d: Remaining = %q, want %q", tt.parallelism, got, tt.want)
		}
	}
}

func TestTaskSummaryEstimateOnlyForActiveJobs(t *testing.T) {
	job := &meta.JobMetadata{JobStatus: meta.JobQueued, Metadata: []byte(`{"image_count": 30}`)}
	if got := toTaskSummary(job, time.Now(), 60).Estimate; got != "30 min" {
		t.Errorf("queued Estimate = %q, want %q", got, "30 min")
	}

	now := time.Now()
	startedAt := now.Add(-10 * time.Minute)
	job.JobStatus = meta.JobRunning
	job.StartedAt = &startedAt
	if got := toTaskSummary(job, now, 60).Estimate; got != "20 min" {
		t.Errorf("running Estimate = %q, want %q", got, "20 min")
	}

	job.JobStatus = meta.JobCompleted
	if got := toTaskSummary(job, time.Now(), 60).Estimate; got != "" {
		t.Errorf("completed Estimate = %q, want empty", got)
	}
}
