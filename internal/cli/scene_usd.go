package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/gateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/scene"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/ui"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/usd"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/version"
)

const (
	checkFlag    = "check"
	parallelFlag = "parallel"
)

func addUSDFlags(cmd *cobra.Command, withParallel bool) {
	flags := cmd.Flags()
	flags.Bool(checkFlag, false, "validate the file list with the gateway's dry run (POST /uploads/validate) and exit; uploads nothing")
	if withParallel {
		flags.Int(parallelFlag, usd.DefaultParallel, "batches of a large OpenUSD upload in flight at once")
	}
}

// usdOptions reads --check and --parallel; --check and --dry-run together
// is a usage error, as is --parallel below one.
func usdOptions(cmd *cobra.Command) (check bool, parallel int, err error) {
	flags := cmd.Flags()
	check, _ = flags.GetBool(checkFlag)
	dryRun, _ := flags.GetBool(dryRunFlag)
	if check && dryRun {
		return false, 0, usageErrorf("--%s and --%s cannot be combined: --%s is offline, --%s asks the gateway", checkFlag, dryRunFlag, dryRunFlag, checkFlag)
	}
	parallel = usd.DefaultParallel
	if flags.Lookup(parallelFlag) != nil {
		parallel, _ = flags.GetInt(parallelFlag)
		if parallel < 1 {
			return false, 0, usageErrorf("invalid --%s %d: want 1 or more", parallelFlag, parallel)
		}
	}
	return check, parallel, nil
}

// runSceneUploadUSD is scene upload for a directory holding an OpenUSD
// scene. local planning first; the gateway chooses single or batched.
func runSceneUploadUSD(cmd *cobra.Command, rt *runtime, dir, name, sceneID string) error {
	flags := cmd.Flags()
	dryRun, _ := flags.GetBool(dryRunFlag)
	check, parallel, err := usdOptions(cmd)
	if err != nil {
		return err
	}
	local, err := scene.PlanUSD(dir)
	if err != nil {
		return planFailure(rt, err)
	}
	for _, warning := range local.Warnings {
		rt.log.Warn("%s", warning)
	}
	knownName := name
	if knownName == "" && local.Existing != nil {
		knownName = local.Existing.SceneName
	}
	if sceneID == "" && knownName == "" {
		return &usageError{message: scene.ErrNoSceneName.Error()}
	}
	if sceneID != "" && !flags.Changed(sceneIDFlag) {
		rt.log.Info("Uploading a new version of scene %s (scene id from configuration; pass --%s without C3D_SCENE_ID to create a new scene)",
			sceneID, sceneNameFlag)
	}
	rt.log.Info("OpenUSD scene: root %s, %d files, %d bytes", local.Local.Root.Path, len(local.Local.Files), local.Local.TotalBytes)

	if dryRun {
		dryName := name
		if knownName == "" {
			dryName = runTimeSceneName
		}
		plan, err := scene.FinalizeUSD(local, dryName, version.SDKVersion())
		if err != nil {
			return err
		}
		return printUSDDryRun(rt, plan.StartRequest(sceneID), plan.Parts, scene.UploadPath(sceneID))
	}
	ctx := cmd.Context()
	if check {
		plan, err := scene.FinalizeUSD(local, orRunTime(name, knownName), version.SDKVersion())
		if err != nil {
			return err
		}
		return runCheck(cmd, rt, plan.StartRequest(sceneID))
	}

	if err := scene.CheckSettingsWritable(local.Dir()); err != nil {
		return planFailure(rt, err)
	}
	if err := preflight(ctx, rt); err != nil {
		return err
	}
	client := rt.client()
	previousLatest := 0
	if sceneID != "" {
		info, err := scene.Describe(ctx, client, sceneID)
		if err != nil {
			return err
		}
		if latest, ok := scene.LatestVersion(info); ok {
			previousLatest = latest.Number
		}
		if knownName == "" {
			name = info.SceneName
		}
	}
	plan, err := scene.FinalizeUSD(local, name, version.SDKVersion())
	if errors.Is(err, scene.ErrNoSceneName) {
		return &usageError{message: err.Error()}
	}
	if err != nil {
		return err
	}

	progress := uploadProgress(rt, local.TotalBytes()+int64(len(plan.SettingsBytes)))
	result, err := scene.UploadUSD(ctx, client, plan, sceneID, previousLatest, scene.USDOptions{Parallel: parallel}, rt.log, progress)
	if err != nil {
		if result.SceneID != "" {
			if printErr := printSceneResult(rt, result); printErr != nil {
				return printErr
			}
		}
		return usdUploadFailure(ctx, err, result.UploadID, result.FileCount)
	}
	if err := printSceneResult(rt, result); err != nil {
		return err
	}
	if result.ConcurrentVersions {
		return &codedError{
			code: exitFailure, kind: "concurrent_versions",
			message: fmt.Sprintf("The upload finished, but versions %s appeared while it ran, so this upload cannot be told from another. Check with: %s",
				joinNumbers(result.CandidateVersions), sceneShowCommand(result.SceneID)),
		}
	}
	if result.ScreenshotFailed {
		rt.log.Warn("Set the screenshot with: %s scene screenshot --%s %s --%s %d --%s <screenshot.png>", binaryName, sceneIDFlag, result.SceneID, versionFlag, result.VersionNumber, fileFlag)
	}
	return nil
}

func orRunTime(name, known string) string {
	if known == "" {
		return runTimeSceneName
	}
	return name
}

// usdUploadFailure words a failure of an OpenUSD upload: a batched upload
// that was interrupted or incomplete names its upload id.
func usdUploadFailure(ctx context.Context, err error, uploadID string, fileCount int) error {
	var notVisible *scene.VersionNotVisibleError
	var incomplete *usd.IncompleteError
	var completed *usd.CompletedError
	var batch *usd.BatchError
	switch {
	case errors.As(err, &completed):
		return &codedError{code: exitFailure, kind: "upload_already_completed",
			message: completed.Error() + ". The files are unchanged since that upload; edit one or upload into another version."}
	case errors.As(err, &notVisible):
		return &codedError{code: exitFailure, kind: "version_not_visible", message: notVisibleMessage(notVisible)}
	case errors.As(err, &incomplete):
		return &codedError{code: exitFailure, kind: "upload_incomplete", message: incomplete.Error() + ". Run the upload again."}
	case errors.As(err, &batch) && ctx.Err() != nil:
		return &codedError{code: exitFailure, kind: gateway.Interrupted.String(),
			message: fmt.Sprintf("The upload was interrupted after %d files of upload %s were listed; the gateway keeps what was stored. Run the upload again.", fileCount, uploadID)}
	case errors.As(err, &batch):
		var gerr *gateway.Error
		if errors.As(err, &gerr) {
			named := *gerr
			named.Context = fmt.Sprintf("Batch %d of upload %s failed", batch.Batch, batch.UploadID)
			return &named
		}
		var finishing *usd.FinishingError
		if errors.As(err, &finishing) {
			return &codedError{code: exitFailure, kind: "upload_finishing",
				message: fmt.Sprintf("Every file of upload %s is stored, but the gateway was still finishing it after %s. Check the version in a few minutes; the upload is not sent again.", finishing.UploadID, finishing.Waited)}
		}
		return &codedError{code: exitFailure, kind: "error", message: batch.Error()}
	}
	return err
}

// runCheck asks the gateway's dry run about req and prints its answer; an
// invalid list exits 4.
func runCheck(cmd *cobra.Command, rt *runtime, req gateway.StartRequest) error {
	ctx := cmd.Context()
	if err := preflight(ctx, rt); err != nil {
		return err
	}
	answer, err := rt.client().ValidateUpload(ctx, req)
	if err != nil {
		return err
	}
	if rt.settings.Format == formatJSON {
		if err := json.NewEncoder(rt.streams.Stdout).Encode(answer); err != nil {
			return err
		}
	} else {
		var b strings.Builder
		fmt.Fprintf(&b, "Valid: %t\n", answer.Valid)
		if answer.Flow != "" {
			fmt.Fprintf(&b, "Flow: %s\n", ui.Printable(answer.Flow))
		}
		if answer.Format != "" {
			fmt.Fprintf(&b, "Format: %s\n", ui.Printable(answer.Format))
		}
		if answer.RootFile != "" {
			fmt.Fprintf(&b, "Root: %s\n", ui.Printable(answer.RootFile))
		}
		fmt.Fprintf(&b, "Files: %d (%d bytes)\n", answer.FileCount, answer.TotalBytes)
		if _, err := io.WriteString(rt.streams.Stdout, b.String()); err != nil {
			return err
		}
	}
	if answer.Valid {
		return nil
	}
	for _, f := range answer.Errors {
		rt.log.Error("%s", f.Line())
	}
	if answer.ErrorsTruncated {
		rt.log.Error("and more: the gateway lists only the first problems")
	}
	return &codedError{code: exitUsage, kind: gateway.FilesRejected.String(),
		message: fmt.Sprintf("the gateway's check found %d problems with the upload; fix them and run the upload again", len(answer.Errors))}
}

type usdDryRun struct {
	dryRunRequest
	Start gateway.StartRequest `json:"start"`
	// SingleRoute is the route the files go to when the gateway answers the
	// single flow; a batched flow sends them to the upload the start names.
	SingleRoute string `json:"singleRoute"`
}

// printUSDDryRun prints the start and, as the request's parts, what the
// single flow would send.
func printUSDDryRun(rt *runtime, start gateway.StartRequest, parts []gateway.Part, singleRoute string) error {
	request := usdDryRun{dryRunRequest: newDryRunRequest(rt, http.MethodPost, "/uploads", parts), Start: start, SingleRoute: singleRoute}
	extra := fmt.Sprintf("Start: POST /uploads with target %s and %d files; the gateway answers single or batched\nSingle: POST %s with the parts above\nBatched: PUT the files in batches to the upload the start names\n",
		start.Target.Kind, len(start.Files), singleRoute)
	return printDryRun(rt, request.dryRunRequest, request, extra)
}
