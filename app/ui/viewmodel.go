package ui

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hotosm/scaleodm/app/meta"
)

var statusLabels = map[int]string{
	meta.StatusCodeQueued:    "QUEUED",
	meta.StatusCodeRunning:   "RUNNING",
	meta.StatusCodeFailed:    "FAILED",
	meta.StatusCodeCompleted: "COMPLETED",
	meta.StatusCodeCanceled:  "CANCELED",
}

type taskSummary struct {
	UUID         string `json:"uuid"`
	ProjectID    string `json:"projectID"`
	ProjectURL   string `json:"projectURL"`
	Status       string `json:"status"`
	StatusLabel  string `json:"statusLabel"`
	StatusCode   int    `json:"statusCode"`
	Progress     int    `json:"progress"`
	CreatedAt    string `json:"createdAt"`
	StartedAt    string `json:"startedAt,omitempty"`
	CompletedAt  string `json:"completedAt,omitempty"`
	RunDuration  string `json:"runDuration,omitempty"`
	Estimate     string `json:"estimate,omitempty"`
	CreatedAtAgo string `json:"createdAtAgo"`
	ImageCount   int    `json:"imageCount"`
	ErrorMessage string `json:"errorMessage"`
}

type taskOption struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type taskAsset struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type taskDetail struct {
	Task    taskSummary  `json:"task"`
	ReadS3  string       `json:"readS3Path"`
	WriteS3 string       `json:"writeS3Path"`
	Region  string       `json:"s3Region"`
	Error   string       `json:"error,omitempty"`
	Options []taskOption `json:"options"`
	Assets  []taskAsset  `json:"assets"`
}

type queueSummary struct {
	ActiveJobs int    `json:"activeJobs"`
	Remaining  string `json:"remaining,omitempty"`
}

type tasksPageData struct {
	Title      string
	ReadOnly   bool
	Queue      queueSummary
	Tasks      []taskSummary
	Status     string
	ProjectID  string
	Limit      int
	Page       int
	HasPrev    bool
	HasNext    bool
	PrevQuery  string
	NextQuery  string
	BannerText string
	Version    string
}

type taskDetailPageData struct {
	Title      string
	ReadOnly   bool
	Task       taskDetail
	BannerText string
	Version    string
}

// buildTasksQuery renders the /ui querystring for a given page while preserving
// the active status/project/limit filters, so pagination links keep the view.
func buildTasksQuery(status, projectID string, limit, page int) string {
	if page < 1 {
		page = 1
	}
	values := url.Values{}
	if status != "" {
		values.Set("status", status)
	}
	if projectID != "" {
		values.Set("projectID", projectID)
	}
	if limit > 0 {
		values.Set("limit", strconv.Itoa(limit))
	}
	values.Set("page", strconv.Itoa(page))
	return "?" + values.Encode()
}

func getImageCount(metadata []byte) int {
	fields := map[string]interface{}{}
	err := json.Unmarshal(metadata, &fields)
	if err != nil {
		return 0
	}
	value, ok := fields["image_count"]
	if !ok {
		return 0
	}
	switch n := value.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

func estimateRemaining(job *meta.JobMetadata, secondsPerImage float64, now time.Time) time.Duration {
	seconds := float64(getImageCount(job.Metadata)) * secondsPerImage
	left := time.Duration(seconds * float64(time.Second))
	if job.StartedAt != nil {
		left -= now.Sub(*job.StartedAt)
	}
	return max(left, 0)
}

// Running jobs take slots first, then queued jobs oldest first.
// parallelism 0 is unlimited.
func toQueueSummary(active []*meta.JobMetadata, secondsPerImage float64, parallelism int, now time.Time) queueSummary {
	jobs := slices.Clone(active)
	slices.SortFunc(jobs, func(a, b *meta.JobMetadata) int {
		if a.StartedAt != nil && b.StartedAt == nil {
			return -1
		}
		if a.StartedAt == nil && b.StartedAt != nil {
			return 1
		}
		return a.CreatedAt.Compare(b.CreatedAt)
	})

	if parallelism <= 0 {
		parallelism = max(len(jobs), 1)
	}
	slots := make([]time.Duration, parallelism)
	for _, job := range jobs {
		free := slices.Index(slots, slices.Min(slots))
		slots[free] += estimateRemaining(job, secondsPerImage, now)
	}
	summary := queueSummary{ActiveJobs: len(active)}
	if secondsPerImage > 0 {
		summary.Remaining = formatDuration(slices.Max(slots))
	}
	return summary
}

func toTaskSummary(job *meta.JobMetadata, now time.Time, secondsPerImage float64) taskSummary {
	statusCode := job.JobStatus.NodeODMCode()

	summary := taskSummary{
		UUID:         job.WorkflowName,
		ProjectID:    job.ODMProjectID,
		Status:       string(job.JobStatus),
		StatusLabel:  statusLabels[statusCode],
		StatusCode:   statusCode,
		Progress:     job.JobStatus.Progress(),
		CreatedAt:    formatTime(job.CreatedAt),
		CreatedAtAgo: formatAge(now.Sub(job.CreatedAt)),
		ImageCount:   getImageCount(job.Metadata),
	}
	uuid, isProject := strings.CutPrefix(job.ODMProjectID, "DTM-Project-")
	if isProject {
		summary.ProjectURL = "https://drone.hotosm.org/projects/" + uuid
	}
	if job.ErrorMessage != nil {
		summary.ErrorMessage = *job.ErrorMessage
	}
	if job.StartedAt != nil {
		summary.StartedAt = formatTime(*job.StartedAt)
	}
	if job.CompletedAt != nil {
		summary.CompletedAt = formatTime(*job.CompletedAt)
	}
	// Jobs canceled while queued have CompletedAt but no StartedAt.
	if job.StartedAt != nil && job.CompletedAt != nil {
		summary.RunDuration = formatDuration(job.CompletedAt.Sub(*job.StartedAt))
	}
	estimate := estimateRemaining(job, secondsPerImage, now)
	if estimate > 0 && !job.JobStatus.IsTerminal() {
		summary.Estimate = formatDuration(estimate)
	}
	return summary
}

func toTaskDetail(job *meta.JobMetadata, now time.Time, secondsPerImage float64) taskDetail {
	summary := toTaskSummary(job, now, secondsPerImage)
	detail := taskDetail{
		Task:    summary,
		ReadS3:  job.ReadS3Path,
		WriteS3: job.WriteS3Path,
		Region:  job.S3Region,
		Options: parseOptions(job.ODMFlags),
		Assets:  completedAssets(job.WorkflowName, job.JobStatus, job.WriteS3Path),
	}
	if job.ErrorMessage != nil {
		detail.Error = *job.ErrorMessage
	}
	return detail
}

func formatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04Z")
}

func formatDuration(d time.Duration) string {
	min := int(d.Minutes())
	if min < 60 {
		return fmt.Sprintf("%d min", min)
	}
	return fmt.Sprintf("%d h %d min", int(min/60), min%60)
}

func formatAge(d time.Duration) string {
	if d < time.Minute {
		return "just now"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func parseOptions(raw json.RawMessage) []taskOption {
	if len(raw) == 0 {
		return nil
	}
	var flags []string
	if err := json.Unmarshal(raw, &flags); err != nil {
		return nil
	}
	options := make([]taskOption, 0, len(flags))
	for _, flag := range flags {
		if !strings.HasPrefix(flag, "--") {
			// Bare value from old pair-format storage: attach to previous option.
			if len(options) > 0 {
				options[len(options)-1].Value = strings.TrimSpace(flag)
			}
			continue
		}
		normalized := strings.TrimSpace(strings.TrimPrefix(flag, "--"))
		if normalized == "" {
			continue
		}
		name := normalized
		value := "true"
		if key, rawValue, ok := strings.Cut(normalized, "="); ok {
			name = strings.TrimSpace(key)
			value = strings.TrimSpace(rawValue)
			if value == "" {
				value = "true"
			}
		}
		options = append(options, taskOption{Name: name, Value: value})
	}
	return options
}

// primaryAssetDef maps an output's display name to its download alias: the
// single path segment for /task/{uuid}/download/{asset} that the API resolves to
// the real object (synthesizing all.zip) at download time.
type primaryAssetDef struct {
	name  string
	alias string
}

var primaryAssetDefs = []primaryAssetDef{
	{name: "all.zip", alias: "all.zip"},
	{name: "orthophoto.tif", alias: "orthophoto"},
	{name: "dsm.tif", alias: "dsm"},
	{name: "dtm.tif", alias: "dtm"},
	{name: "point cloud", alias: "point_cloud"},
}

// taskDownloadURL points at the /ui-scoped download route (an alias for the
// NodeODM /task/{uuid}/download/{asset} handler) so links resolve through the
// UI-only ingress, which routes only /ui.
func taskDownloadURL(uuid, alias string) string {
	return path.Join("/ui/api/tasks", url.PathEscape(uuid), "download", alias)
}

// completedAssets returns the download links for a finished task, or nil (JSON
// null) while it is still processing. The API validates each link at download
// time, so an output the run didn't produce simply 404s - no S3 probing here.
func completedAssets(uuid string, status meta.JobStatus, writeS3Path string) []taskAsset {
	if strings.TrimSpace(writeS3Path) == "" || status != meta.JobCompleted {
		return nil
	}
	assets := make([]taskAsset, 0, len(primaryAssetDefs))
	for _, def := range primaryAssetDefs {
		assets = append(assets, taskAsset{Name: def.name, URL: taskDownloadURL(uuid, def.alias)})
	}
	return assets
}
