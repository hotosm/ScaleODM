package ui

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hotosm/scaleodm/app/config"
	"github.com/hotosm/scaleodm/app/meta"
	"github.com/hotosm/scaleodm/app/workflows"
)

const (
	defaultLimit = 25
	maxLimit     = 200
)

//go:embed templates/*.tmpl static/*
var embeddedFiles embed.FS

type Handler struct {
	metadataStore *meta.Store
	workflow      workflows.WorkflowClient
	readonly      bool
	version       string
	templates     *template.Template
	static        http.Handler
}

func NewHandler(metadataStore *meta.Store, workflow workflows.WorkflowClient, readonly bool, version string) (*Handler, error) {
	templates, err := template.ParseFS(
		embeddedFiles,
		"templates/layout.html.tmpl",
		"templates/tasks.html.tmpl",
		"templates/task_detail.html.tmpl",
	)
	if err != nil {
		return nil, err
	}

	staticFS, err := fs.Sub(embeddedFiles, "static")
	if err != nil {
		return nil, err
	}

	return &Handler{
		metadataStore: metadataStore,
		workflow:      workflow,
		readonly:      readonly,
		version:       version,
		templates:     templates,
		static:        http.FileServer(http.FS(staticFS)),
	}, nil
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /ui", h.withSecurityHeaders(http.HandlerFunc(h.handleTasksPage)))
	mux.Handle("GET /ui/tasks/{uuid}", h.withSecurityHeaders(http.HandlerFunc(h.handleTaskDetailPage)))

	mux.Handle("GET /ui/api/tasks", h.withSecurityHeaders(http.HandlerFunc(h.handleTasksJSON)))
	mux.Handle("GET /ui/api/tasks/{uuid}", h.withSecurityHeaders(http.HandlerFunc(h.handleTaskDetailJSON)))
	mux.Handle("GET /ui/api/tasks/{uuid}/output", h.withSecurityHeaders(http.HandlerFunc(h.handleTaskOutput)))

	mux.Handle("GET /ui/static/", h.withSecurityHeaders(http.StripPrefix("/ui/static/", h.static)))
}

func (h *Handler) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) handleTasksPage(w http.ResponseWriter, r *http.Request) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	projectID := strings.TrimSpace(r.URL.Query().Get("projectID"))
	limit, err := parseLimit(r.URL.Query().Get("limit"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	page, err := parsePage(r.URL.Query().Get("page"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	jobs, hasNext, err := h.listJobsPage(r.Context(), status, projectID, limit, page)
	if err != nil {
		http.Error(w, "failed to list jobs", http.StatusInternalServerError)
		return
	}

	now := time.Now().UTC()
	rate, queue := h.loadQueue(r.Context(), now)

	h.applyLiveStatuses(r.Context(), jobs)
	jobs = filterJobsByStatus(jobs, status)

	tasks := make([]taskSummary, 0, len(jobs))
	for _, job := range jobs {
		tasks = append(tasks, toTaskSummary(job, now, rate))
	}

	data := tasksPageData{
		Title:      "ScaleODM UI",
		ReadOnly:   h.readonly,
		Queue:      queue,
		Tasks:      tasks,
		Status:     status,
		ProjectID:  projectID,
		Limit:      limit,
		Page:       page,
		HasPrev:    page > 1,
		HasNext:    hasNext,
		PrevQuery:  buildTasksQuery(status, projectID, limit, page-1),
		NextQuery:  buildTasksQuery(status, projectID, limit, page+1),
		BannerText: "No authentication is enabled. Use this UI only on trusted internal networks.",
		Version:    h.version,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.templates.ExecuteTemplate(w, "tasks", data); err != nil {
		http.Error(w, "failed to render page", http.StatusInternalServerError)
	}
}

// applyLiveStatus shows Argo's current view of a job without saving it. The
// reconciler owns persisting status.
func (h *Handler) applyLiveStatus(ctx context.Context, job *meta.JobMetadata) {
	if h.workflow == nil {
		return
	}
	wf, err := h.workflow.GetWorkflow(ctx, job.WorkflowName)
	if err != nil {
		return
	}
	var msg string
	job.JobStatus, msg = workflows.LiveStatus(job.JobStatus, wf)
	if msg != "" {
		job.ErrorMessage = &msg
	}
}

// applyLiveStatuses runs concurrently so the list page doesn't serialize N
// Argo round-trips.
func (h *Handler) applyLiveStatuses(ctx context.Context, jobs []*meta.JobMetadata) {
	var wg sync.WaitGroup
	for _, job := range jobs {
		if job.JobStatus.IsTerminal() {
			continue
		}
		wg.Add(1)
		go func(j *meta.JobMetadata) {
			defer wg.Done()
			h.applyLiveStatus(ctx, j)
		}(job)
	}
	wg.Wait()
}

// Estimates are optional, so just log rather than break page
func (h *Handler) secondsPerImage(ctx context.Context) float64 {
	rate, err := h.metadataStore.SecondsPerImage(ctx)
	if err != nil {
		log.Printf("failed to estimate seconds per image: %v", err)
	}
	return rate
}

func (h *Handler) loadQueue(ctx context.Context, now time.Time) (float64, queueSummary) {
	rate := h.secondsPerImage(ctx)
	active, err := h.metadataStore.ListActiveJobs(ctx)
	if err != nil {
		log.Printf("failed to list active jobs for queue estimate: %v", err)
		return rate, queueSummary{}
	}
	return rate, toQueueSummary(active, rate, config.SCALEODM_MAX_PARALLEL_JOBS, now)
}

func filterJobsByStatus(jobs []*meta.JobMetadata, status string) []*meta.JobMetadata {
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "" {
		return jobs
	}
	// Reapply the requested DB status filter, since the live Argo status can
	// differ from the stored one.
	filtered := make([]*meta.JobMetadata, 0, len(jobs))
	for _, job := range jobs {
		if string(job.JobStatus) == status {
			filtered = append(filtered, job)
		}
	}
	return filtered
}

func (h *Handler) handleTaskDetailPage(w http.ResponseWriter, r *http.Request) {
	uuid := strings.TrimSpace(r.PathValue("uuid"))
	if uuid == "" {
		http.NotFound(w, r)
		return
	}

	job, err := h.metadataStore.GetJob(r.Context(), uuid)
	if err != nil {
		http.Error(w, "failed to load task", http.StatusInternalServerError)
		return
	}
	if job == nil {
		http.NotFound(w, r)
		return
	}

	h.applyLiveStatus(r.Context(), job)

	data := taskDetailPageData{
		Title:      "Task " + uuid,
		ReadOnly:   h.readonly,
		Task:       toTaskDetail(job, time.Now().UTC(), h.secondsPerImage(r.Context())),
		BannerText: "No authentication is enabled. Use this UI only on trusted internal networks.",
		Version:    h.version,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.templates.ExecuteTemplate(w, "task_detail", data); err != nil {
		http.Error(w, "failed to render page", http.StatusInternalServerError)
	}
}

func (h *Handler) handleTasksJSON(w http.ResponseWriter, r *http.Request) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	projectID := strings.TrimSpace(r.URL.Query().Get("projectID"))
	limit, err := parseLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	page, err := parsePage(r.URL.Query().Get("page"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	jobs, hasNext, err := h.listJobsPage(r.Context(), status, projectID, limit, page)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list jobs"})
		return
	}

	now := time.Now().UTC()
	rate, queue := h.loadQueue(r.Context(), now)

	h.applyLiveStatuses(r.Context(), jobs)
	jobs = filterJobsByStatus(jobs, status)

	tasks := make([]taskSummary, 0, len(jobs))
	for _, job := range jobs {
		tasks = append(tasks, toTaskSummary(job, now, rate))
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"queue":   queue,
		"tasks":   tasks,
		"count":   len(tasks),
		"page":    page,
		"hasNext": hasNext,
	})
}

func (h *Handler) handleTaskDetailJSON(w http.ResponseWriter, r *http.Request) {
	uuid := strings.TrimSpace(r.PathValue("uuid"))
	if uuid == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
		return
	}
	job, err := h.metadataStore.GetJob(r.Context(), uuid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load task"})
		return
	}
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
		return
	}

	h.applyLiveStatus(r.Context(), job)

	writeJSON(w, http.StatusOK, toTaskDetail(job, time.Now().UTC(), h.secondsPerImage(r.Context())))
}

// handleTaskOutput streams the workflow's log directly to the client as
// text/plain. The chunked copy keeps per-request memory flat regardless of
// log size - buffering the whole log in RAM OOM'd the pod at ~100MB+ jobs.
func (h *Handler) handleTaskOutput(w http.ResponseWriter, r *http.Request) {
	uuid := strings.TrimSpace(r.PathValue("uuid"))
	if uuid == "" {
		http.NotFound(w, r)
		return
	}

	job, err := h.metadataStore.GetJob(r.Context(), uuid)
	if err != nil {
		http.Error(w, "failed to load task", http.StatusInternalServerError)
		return
	}
	if job == nil {
		http.NotFound(w, r)
		return
	}

	if h.workflow == nil {
		http.Error(w, "workflow client not initialized", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	var streamErr error
	if strings.TrimSpace(job.WriteS3Path) != "" {
		streamErr = h.workflow.GetWorkflowLogsWithArchiveFallback(r.Context(), job.WorkflowName, w)
	} else {
		streamErr = h.workflow.GetWorkflowLogs(r.Context(), job.WorkflowName, w)
	}
	if streamErr != nil {
		// Headers may already be flushed - we can't reset status here, just log.
		log.Printf("GET /ui/api/tasks/%s/output: failed to stream logs: %v", uuid, streamErr)
	}
}

func parsePage(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 1, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, errors.New("invalid page")
	}
	if value <= 0 {
		return 0, errors.New("page must be greater than 0")
	}
	return value, nil
}

// listJobsPage fetches one page of jobs plus a lookahead row so the caller can
// tell whether a next page exists. It returns the trimmed page and hasNext.
func (h *Handler) listJobsPage(ctx context.Context, status, projectID string, limit, page int) ([]*meta.JobMetadata, bool, error) {
	offset := (page - 1) * limit
	jobs, err := h.metadataStore.ListJobs(ctx, status, projectID, limit+1, offset)
	if err != nil {
		return nil, false, err
	}
	hasNext := len(jobs) > limit
	if hasNext {
		jobs = jobs[:limit]
	}
	return jobs, hasNext, nil
}

func parseLimit(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultLimit, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, errors.New("invalid limit")
	}
	if value <= 0 {
		return 0, errors.New("limit must be greater than 0")
	}
	if value > maxLimit {
		return maxLimit, nil
	}
	return value, nil
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
	}
}
