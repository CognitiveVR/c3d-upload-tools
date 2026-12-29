package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/ui"
)

// The /v0/uploads routes: one way to start any upload.

const (
	FlowSingle  = "single"
	FlowBatched = "batched"

	IdempotencyKeyHeader = "Idempotency-Key"

	uploadsPath         = "/uploads"
	uploadsValidatePath = "/uploads/validate"
)

// Target is what an upload's files are uploaded as. SceneID is empty for a
// new scene; Version is zero for the latest; ObjectID is an object's mesh
// name; Key is an ego's slot.
type Target struct {
	Kind     string `json:"kind"`
	SceneID  string `json:"sceneId,omitempty"`
	Version  int    `json:"version,omitempty"`
	ObjectID string `json:"objectId,omitempty"`
	Key      string `json:"key,omitempty"`
}

// UploadFile is one file of the list a start carries.
type UploadFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// StartRequest is the body of POST /uploads and /uploads/validate. SceneName,
// Scale and SDKVersion are read for a scene only; a zero Scale means 1.
type StartRequest struct {
	Target     Target       `json:"target"`
	SceneName  string       `json:"sceneName,omitempty"`
	Scale      float64      `json:"scale,omitempty"`
	SDKVersion string       `json:"sdkVersion,omitempty"`
	Files      []UploadFile `json:"files"`
}

// Next is where the files go.
type Next struct {
	Method string `json:"method"`
	URL    string `json:"url"`
}

// Limits are the gateway's sizes for this upload.
type Limits struct {
	MaxFiles              int   `json:"maxFiles"`
	MaxFileBytes          int64 `json:"maxFileBytes"`
	MaxRequestBytes       int64 `json:"maxRequestBytes"`
	RecommendedBatchBytes int64 `json:"recommendedBatchBytes"`
	RecommendedBatchFiles int   `json:"recommendedBatchFiles"`
}

// StartAnswer is the body of a successful POST /uploads: a single flow names
// the asset's route in Next; a batched flow also names the upload and the
// version it created.
type StartAnswer struct {
	Flow      string `json:"flow"`
	Format    string `json:"format"`
	Next      Next   `json:"next"`
	UploadID  string `json:"uploadId,omitempty"`
	SceneID   string `json:"sceneId,omitempty"`
	Version   int    `json:"version,omitempty"`
	Completed bool   `json:"completed,omitempty"`
	Limits    Limits `json:"limits"`
}

// ValidateAnswer is the body of POST /uploads/validate. Flow and Format are
// empty when the gateway answered null.
type ValidateAnswer struct {
	Valid           bool      `json:"valid"`
	Flow            string    `json:"flow"`
	Format          string    `json:"format"`
	RootFile        string    `json:"rootFile"`
	FileCount       int       `json:"fileCount"`
	TotalBytes      int64     `json:"totalBytes"`
	Errors          []Finding `json:"errors"`
	ErrorsTruncated bool      `json:"errorsTruncated"`
	Limits          Limits    `json:"limits"`
}

// BatchAnswer is the body of PUT /uploads/{sceneId}/{uploadId}/files. Missing
// names the files still to send when at most 100 remain.
type BatchAnswer struct {
	UploadID  string   `json:"uploadId"`
	SceneID   string   `json:"sceneId"`
	Version   int      `json:"version"`
	Stored    int      `json:"stored"`
	Completed bool     `json:"completed"`
	Finishing bool     `json:"finishing"`
	Remaining int      `json:"remaining"`
	Missing   []string `json:"missing"`
}

// StartUpload posts the file list. idempotencyKey, when not empty, lets a
// repeated start answer the same batched upload.
func (c *Client) StartUpload(ctx context.Context, req StartRequest, idempotencyKey string) (StartAnswer, error) {
	var header http.Header
	if idempotencyKey != "" {
		header = http.Header{IdempotencyKeyHeader: {idempotencyKey}}
	}
	resp, err := c.postJSON(ctx, uploadsPath, nil, req, header)
	if err != nil {
		return StartAnswer{}, c.sceneScoped(err, req)
	}
	var answer StartAnswer
	if err := json.Unmarshal(resp.Body, &answer); err != nil {
		return StartAnswer{}, fmt.Errorf("decode POST %s response: %w", uploadsPath, err)
	}
	if answer.Flow != FlowSingle && answer.Flow != FlowBatched {
		return StartAnswer{}, fmt.Errorf("POST %s answered an unknown flow %q", uploadsPath, answer.Flow)
	}
	return answer, nil
}

// ValidateUpload runs the gateway's dry run of a start; it never writes.
func (c *Client) ValidateUpload(ctx context.Context, req StartRequest) (ValidateAnswer, error) {
	resp, err := c.postJSON(ctx, uploadsValidatePath, nil, req, nil)
	if err != nil {
		return ValidateAnswer{}, c.sceneScoped(err, req)
	}
	var answer ValidateAnswer
	if err := json.Unmarshal(resp.Body, &answer); err != nil {
		return ValidateAnswer{}, fmt.Errorf("decode POST %s response: %w", uploadsValidatePath, err)
	}
	if answer.Errors == nil {
		answer.Errors = []Finding{}
	}
	return answer, nil
}

// PutBatch sends one batch of a batched upload to path (the route of the
// start's Next, made relative with RelativeNext). progress may be nil.
func (c *Client) PutBatch(ctx context.Context, path string, query url.Values, parts []Part, progress *ui.Progress) (BatchAnswer, error) {
	resp, err := c.multipart(ctx, http.MethodPut, path, query, parts, progress, false)
	if err != nil {
		return BatchAnswer{}, err
	}
	var answer BatchAnswer
	if err := json.Unmarshal(resp.Body, &answer); err != nil {
		return BatchAnswer{}, fmt.Errorf("decode PUT %s response: %w", path, err)
	}
	return answer, nil
}

// RelativeNext turns the URL of a start's Next, which is relative to the
// gateway's origin and includes the API version path, into a path relative
// to this client's base URL plus its query. A URL for another host or
// outside the base path is refused.
func (c *Client) RelativeNext(next string) (string, url.Values, error) {
	u, err := url.Parse(next)
	if err != nil {
		return "", nil, fmt.Errorf("the gateway answered an unusable next URL %q: %w", next, err)
	}
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return "", nil, err
	}
	if u.Host != "" && !strings.EqualFold(u.Host, base.Host) {
		return "", nil, fmt.Errorf("the gateway answered a next URL on another host, %s; refusing to send the API key there", u.Host)
	}
	basePath := strings.TrimRight(base.EscapedPath(), "/")
	rest, ok := strings.CutPrefix(u.EscapedPath(), basePath)
	if !ok || !strings.HasPrefix(rest, "/") {
		return "", nil, fmt.Errorf("the gateway answered a next URL outside its API, %q", next)
	}
	return rest, u.Query(), nil
}

// RouteSegments splits an escaped route path into its decoded segments:
// "/objects/s/Blue%20Shield" gives ["objects", "s", "Blue Shield"]. A
// segment that does not decode is kept as sent.
func RouteSegments(path string) []string {
	var segs []string
	for _, seg := range strings.Split(strings.Trim(path, "/"), "/") {
		if decoded, err := url.PathUnescape(seg); err == nil {
			seg = decoded
		}
		segs = append(segs, seg)
	}
	return segs
}

// sceneScoped reads a 401 to a start or validate that names a scene as the
// scene check's refusal, as on the asset routes: the key itself passed the
// preflight.
func (c *Client) sceneScoped(err error, req StartRequest) error {
	var gerr *Error
	if req.Target.SceneID != "" && c.preflighted.Load() && errors.As(err, &gerr) && gerr.Kind == Unauthorized && gerr.Code == "UNAUTHORIZED" {
		gerr.Kind = SceneNotAccessible
	}
	return err
}

// IsRetryableBatchError reports a batch or start failure that a later
// attempt of the same request may not repeat: 429, a 5xx (the gateway
// answers 503 when it could not finish the upload or check the idempotency
// key, and the files it stored stay stored), 409 START_IN_PROGRESS, or a
// network error.
func IsRetryableBatchError(err error) bool {
	var gerr *Error
	if !errors.As(err, &gerr) {
		return false
	}
	switch {
	case gerr.Kind == Network:
		return true
	case gerr.StatusCode == http.StatusConflict:
		return gerr.Code == "START_IN_PROGRESS"
	}
	return retryableStatus(gerr.StatusCode)
}

// RetryDelay is the wait before attempt number attempt is repeated: err's
// Retry-After when the gateway sent one, else a doubling delay with jitter.
func (c *Client) RetryDelay(attempt int, err error) time.Duration {
	retryAfter := ""
	var gerr *Error
	if errors.As(err, &gerr) {
		retryAfter = gerr.RetryAfter
	}
	return c.retryDelay(attempt, retryAfter)
}

// Sleep waits for d or until ctx is done.
func (c *Client) Sleep(ctx context.Context, d time.Duration) error { return c.sleep(ctx, d) }
