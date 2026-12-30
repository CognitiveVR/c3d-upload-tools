package scene

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/gateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/ui"
)

var versionWait = DefaultVersionWait

var createdSceneID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

// Result is the outcome of a scene upload. When ConcurrentVersions is true
// the upload cannot be told from another one, so VersionNumber and VersionID
// are zero and CandidateVersions lists the versions that appeared.
type Result struct {
	SceneID            string `json:"sceneId"`
	Created            bool   `json:"created"`
	VersionNumber      int    `json:"versionNumber,omitempty"`
	VersionID          int64  `json:"versionId,omitempty"`
	CandidateVersions  []int  `json:"candidateVersions,omitempty"`
	ConcurrentVersions bool   `json:"concurrentVersions,omitempty"`

	// The fields below are set for an OpenUSD upload: how the gateway took
	// it, the upload id of a batched one, and how many files and batches.
	Flow             string `json:"flow,omitempty"`
	Format           string `json:"format,omitempty"`
	UploadID         string `json:"uploadId,omitempty"`
	FileCount        int    `json:"fileCount,omitempty"`
	Batches          int    `json:"batches,omitempty"`
	ScreenshotFailed bool   `json:"screenshotFailed,omitempty"`
}

// UploadPath is the route that creates a scene (sceneID empty) or a new
// version of sceneID.
func UploadPath(sceneID string) string {
	if sceneID == "" {
		return "/scenes"
	}
	return "/scenes/" + url.PathEscape(sceneID)
}

// Upload sends plan as a new scene (sceneID empty) or as a new version of
// sceneID, whose latest version before the upload was previousLatest. Once
// the gateway accepts it, settings.json is written into the scene directory
// (a failure is only a warning) and Upload waits for the new version to
// appear. Any error after the gateway
// accepted the upload comes back with the Result filled in as far as it is
// known, so callers can still report the scene id.
func Upload(ctx context.Context, client *gateway.Client, plan *UploadPlan, sceneID string, previousLatest int, log *ui.Logger, progress *ui.Progress) (Result, error) {
	if log == nil {
		log = ui.New(io.Discard, ui.Options{})
	}
	defer progress.Abort()
	resp, err := client.PostMultipart(ctx, UploadPath(sceneID), nil, plan.Parts, progress)
	if err != nil {
		return Result{}, err
	}
	progress.Done()
	return accepted(ctx, client, resp, Result{SceneID: sceneID, Created: sceneID == ""}, plan.Local.Dir, plan.SettingsBytes, previousLatest, log)
}

// accepted finishes a single-request scene upload the gateway accepted: the
// new scene's id is read from resp, settings.json is written into dir, and
// the new version is waited for.
func accepted(ctx context.Context, client *gateway.Client, resp *gateway.Response, result Result, dir string, settingsBytes []byte, previousLatest int, log *ui.Logger) (Result, error) {
	if result.Created {
		id := strings.TrimSpace(string(resp.Body))
		if !createdSceneID.MatchString(id) {
			result.SceneID = ""
			return result, fmt.Errorf("the gateway accepted the new scene but answered with an unusable scene id %q", id)
		}
		result.SceneID = id
	}
	if err := WriteSettings(dir, settingsBytes); err != nil {
		log.Warn("The gateway accepted the upload as scene %s, but settings.json could not be written to %s: %v",
			result.SceneID, dir, err)
	}
	log.Info("Uploaded to scene %s; waiting for the new version to appear", result.SceneID)

	version, _, err := WaitForVersion(ctx, client, result.SceneID, previousLatest+1, versionWait)
	var concurrent *ConcurrentVersionsError
	switch {
	case errors.As(err, &concurrent):
		result.ConcurrentVersions = true
		result.CandidateVersions = concurrent.Candidates
		err = nil
	case err == nil:
		result.VersionNumber = version.Number
		result.VersionID = version.ID
		log.Info("Scene %s version %d is ready", result.SceneID, version.Number)
	}
	if previousLatest > 0 {
		if result.VersionNumber > 0 {
			log.Warn("objects, manifests and egos belong to a scene version; upload them again for version %d", result.VersionNumber)
		} else {
			log.Warn("objects, manifests and egos belong to a scene version; upload them again for the new version")
		}
	}
	return result, err
}
