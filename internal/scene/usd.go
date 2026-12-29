package scene

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strconv"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/gateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/localfile"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/ui"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/usd"
)

// USDPlan is an OpenUSD scene directory as read locally: the file tree
// without the screenshot and settings.json, which are handled apart.
type USDPlan struct {
	Local      *usd.Plan
	Screenshot string
	Existing   *Settings
	Warnings   []string

	screenshot localfile.File
}

// Dir is the scene directory.
func (p *USDPlan) Dir() string { return p.Local.Dir }

// TotalBytes counts the files and the screenshot.
func (p *USDPlan) TotalBytes() int64 { return p.Local.TotalBytes + p.screenshot.Size }

// IsUSD reports whether dir holds an OpenUSD scene: any .usd, .usda, .usdc
// or .usdz file at any depth.
func IsUSD(dir string) (bool, error) {
	return usd.ContainsUSD(dir)
}

// PlanUSD reads dir as an OpenUSD scene. A tree that fails the gateway's
// rules comes back as a *usd.CheckError.
func PlanUSD(dir string) (*USDPlan, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	local, err := usd.PlanDir(abs, usd.Options{
		Kind: usd.Scene, Exclude: []string{screenshotFileName, settingsFileName}, ExcludeDirs: []string{screenshotDirName},
	})
	if err != nil {
		return nil, err
	}
	p := &USDPlan{Local: local, Warnings: local.Warnings}
	var screenshotWarnings []string
	if p.screenshot, screenshotWarnings, err = findScreenshot(abs); err != nil {
		return nil, err
	}
	p.Screenshot = p.screenshot.Path
	p.Warnings = append(p.Warnings, screenshotWarnings...)
	if p.Existing, err = ReadSettings(abs); err != nil {
		return nil, err
	}
	return p, nil
}

// USDUploadPlan is a USDPlan with its settings.json built. Files is the list
// the start carries; Parts is the single-request body: the files and
// settings.json under field file, the uploadManifest field, then the
// screenshot.
type USDUploadPlan struct {
	Local         *USDPlan
	SceneName     string
	Settings      Settings
	SettingsBytes []byte
	Files         []gateway.UploadFile
	Parts         []gateway.Part
}

// FinalizeUSD builds settings.json in memory for sceneName (empty keeps the
// existing name) and lays out the single-request parts.
func FinalizeUSD(local *USDPlan, sceneName, sdkVersion string) (*USDUploadPlan, error) {
	data, settings, err := BuildSettings(local.Existing, sceneName, sdkVersion)
	if err != nil {
		return nil, err
	}
	plan := &USDUploadPlan{Local: local, SceneName: settings.SceneName, Settings: settings, SettingsBytes: data, Files: usd.StartFiles(local.Local)}
	plan.Parts = append(plan.Parts, local.Local.Parts("file")...)
	plan.Parts = append(plan.Parts, gateway.BytesPart("file", settingsFileName, "application/json", data))
	listed := append(local.Local.Entries(), usd.FileEntry{Path: settingsFileName, Size: int64(len(data))}, usd.FileEntry{Path: screenshotFileName, Size: local.screenshot.Size})
	plan.Parts = append(plan.Parts, usd.ManifestPart(listed))
	plan.Parts = append(plan.Parts, localfile.PartIn("screenshot", local.Local.Dir, local.screenshot))
	return plan, nil
}

// StartRequest is the body of the start for plan: a new scene when sceneID
// is empty, else a new version of sceneID.
func (plan *USDUploadPlan) StartRequest(sceneID string) gateway.StartRequest {
	return gateway.StartRequest{
		Target:     gateway.Target{Kind: "scene", SceneID: sceneID},
		SceneName:  plan.Settings.SceneName,
		Scale:      plan.Settings.Scale,
		SDKVersion: plan.Settings.SDKVersion,
		Files:      plan.Files,
	}
}

// USDOptions shape an OpenUSD upload.
type USDOptions struct {
	// Parallel is how many batches are in flight at once; below one means
	// the default.
	Parallel int
	// Limits override the start's limits for the batch sizes; zero fields
	// take the gateway's.
	Limits gateway.Limits
}

// UploadUSD starts the upload and follows the flow the gateway chose: in
// single, the files go to the asset's route in one request and the new
// version is waited for as for a glTF scene; in batched, they go in batches
// to the upload the start created, then the screenshot is replaced and
// settings.json written. Any error after the gateway accepted something
// comes back with the Result filled in as far as it is known.
func UploadUSD(ctx context.Context, client *gateway.Client, plan *USDUploadPlan, sceneID string, previousLatest int, opts USDOptions, log *ui.Logger, progress *ui.Progress) (Result, error) {
	if log == nil {
		log = ui.New(io.Discard, ui.Options{})
	}
	defer progress.Abort()
	req := plan.StartRequest(sceneID)
	answer, err := usd.Start(ctx, client, req, usd.IdempotencyKey(req, plan.Local.Local.Files), log)
	if err != nil {
		return Result{}, err
	}
	path, query, err := client.RelativeNext(answer.Next.URL)
	if err != nil {
		return Result{}, err
	}
	result := Result{SceneID: sceneID, Created: sceneID == "", Flow: answer.Flow, Format: answer.Format, FileCount: len(plan.Files)}

	if answer.Flow == gateway.FlowSingle {
		log.Info("The gateway takes this upload in one request")
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		if !isSceneRoute(path, sceneID == "") {
			return Result{}, fmt.Errorf("the gateway answered the route %s for this upload; expected %s", path, UploadPath(sceneID))
		}
		resp, err := client.PostMultipart(ctx, path, nil, plan.Parts, progress)
		if err != nil {
			return Result{}, err
		}
		progress.Done()
		return accepted(ctx, client, resp, result, plan.Local.Dir(), plan.SettingsBytes, previousLatest, log)
	}

	result.SceneID, result.VersionNumber, result.UploadID = answer.SceneID, answer.Version, answer.UploadID
	limits := answer.Limits
	if opts.Limits.RecommendedBatchBytes > 0 {
		limits.RecommendedBatchBytes = opts.Limits.RecommendedBatchBytes
	}
	if opts.Limits.RecommendedBatchFiles > 0 {
		limits.RecommendedBatchFiles = opts.Limits.RecommendedBatchFiles
	}
	batches := usd.Batches(plan.Local.Local.Files, limits.RecommendedBatchFiles, limits.RecommendedBatchBytes)
	result.Batches = len(batches)
	log.Info("The gateway takes this upload in %d batches as upload %s of scene %s version %d", len(batches), answer.UploadID, answer.SceneID, answer.Version)
	parallel := opts.Parallel
	if parallel < 1 {
		parallel = usd.DefaultParallel
	}
	if _, err := usd.SendBatches(ctx, client, answer.UploadID, path, query, batches, parallel, log, progress); err != nil {
		return result, err
	}
	progress.Done()
	log.Info("Upload %s is complete; scene %s version %d is being converted", answer.UploadID, answer.SceneID, answer.Version)

	if err := ReplaceScreenshot(ctx, client, answer.SceneID, answer.Version, plan.Local.screenshot, plan.Local.Local.Dir); err != nil {
		log.Warn("The upload is complete, but the screenshot could not be set: %v", err)
		result.ScreenshotFailed = true
	}
	if err := WriteSettings(plan.Local.Local.Dir, plan.SettingsBytes); err != nil {
		log.Warn("The upload is complete, but settings.json could not be written to %s: %v", plan.Local.Local.Dir, err)
	}
	return result, nil
}

// isSceneRoute reports whether path is the create route (newScene) or the
// update route of a scene. The gateway names the scene by the id it stores
// it under, which may differ from the id the user gave, so the id itself is
// not compared.
func isSceneRoute(path string, newScene bool) bool {
	seg := gateway.RouteSegments(path)
	if newScene {
		return len(seg) == 1 && seg[0] == "scenes"
	}
	return len(seg) == 2 && seg[0] == "scenes" && seg[1] != ""
}

// ScreenshotPath is the route that replaces a version's screenshot.
func ScreenshotPath(sceneID string) string {
	return "/scenes/" + url.PathEscape(sceneID) + "/screenshot"
}

// ReplaceScreenshot posts screenshot, a file below dir, as the screenshot of
// version versionNumber of scene sceneID.
func ReplaceScreenshot(ctx context.Context, client *gateway.Client, sceneID string, versionNumber int, screenshot localfile.File, dir string) error {
	query := url.Values{"version": {strconv.Itoa(versionNumber)}}
	part := localfile.PartIn("screenshot", dir, screenshot)
	_, err := client.PostMultipart(ctx, ScreenshotPath(sceneID), query, []gateway.Part{part}, nil)
	return err
}
