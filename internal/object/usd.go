package object

import (
	"context"
	"fmt"
	"io"
	"path/filepath"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/gateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/localfile"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/model"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/ui"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/usd"
)

// USDPlan is an OpenUSD object directory as read locally. Files is the list
// a start carries; Parts is the single-request body: the files under field
// file, the thumbnail, then the uploadManifest field. A batched upload
// sends the files alone, as the gateway takes no thumbnail there.
type USDPlan struct {
	Dir        string
	Mesh       string
	Local      *usd.Plan
	Thumbnail  localfile.File
	Files      []gateway.UploadFile
	Parts      []gateway.Part
	TotalBytes int64
	Warnings   []string
}

// IsUSD reports whether dir holds an OpenUSD object.
func IsUSD(dir string) (bool, error) {
	return usd.ContainsUSD(dir)
}

// PlanUSD reads dir as an OpenUSD object named mesh. A tree that fails the
// gateway's rules comes back as a *usd.CheckError.
func PlanUSD(dir, mesh string) (*USDPlan, error) {
	if err := model.SafeSegment(mesh); err != nil {
		return nil, fmt.Errorf("invalid object filename: %w", err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	local, err := usd.PlanDir(abs, usd.Options{Kind: usd.Object, Exclude: []string{ThumbnailFileName}})
	if err != nil {
		return nil, err
	}
	thumbnail, err := findThumbnail(abs)
	if err != nil {
		return nil, err
	}
	p := &USDPlan{Dir: abs, Mesh: mesh, Local: local, Thumbnail: thumbnail, Warnings: local.Warnings, Files: usd.StartFiles(local)}
	p.Parts = append(p.Parts, local.Parts("file")...)
	p.Parts = append(p.Parts, localfile.PartIn("file", abs, thumbnail))
	p.Parts = append(p.Parts, usd.ManifestPart(append(local.Entries(), usd.FileEntry{Path: ThumbnailFileName, Size: thumbnail.Size})))
	p.TotalBytes = local.TotalBytes + thumbnail.Size
	return p, nil
}

// StartRequest is the body of the start for plan into version versionNumber
// of scene sceneID.
func (p *USDPlan) StartRequest(sceneID string, versionNumber int, sdkVersion string) gateway.StartRequest {
	return gateway.StartRequest{
		Target:     gateway.Target{Kind: "object", SceneID: sceneID, Version: versionNumber, ObjectID: p.Mesh},
		SDKVersion: sdkVersion,
		Files:      p.Files,
	}
}

// USDResult describes how the gateway took an OpenUSD object upload.
type USDResult struct {
	Flow      string `json:"flow,omitempty"`
	Format    string `json:"format,omitempty"`
	UploadID  string `json:"uploadId,omitempty"`
	FileCount int    `json:"fileCount,omitempty"`
	Batches   int    `json:"batches,omitempty"`
	// ThumbnailSkipped is true for a batched upload, which carries no
	// thumbnail.
	ThumbnailSkipped bool `json:"thumbnailSkipped,omitempty"`
}

// USDOptions shape an OpenUSD object upload.
type USDOptions struct {
	Parallel   int
	SDKVersion string
	Limits     gateway.Limits
}

// UploadUSD starts the upload and follows the flow the gateway chose. Any
// error after the start comes back with the result filled in as far as it
// is known.
func UploadUSD(ctx context.Context, client *gateway.Client, plan *USDPlan, sceneID string, versionNumber int, opts USDOptions, log *ui.Logger, progress *ui.Progress) (USDResult, error) {
	if log == nil {
		log = ui.New(io.Discard, ui.Options{})
	}
	defer progress.Abort()
	req := plan.StartRequest(sceneID, versionNumber, opts.SDKVersion)
	answer, err := usd.Start(ctx, client, req, usd.IdempotencyKey(req, plan.Local.Files), log)
	if err != nil {
		return USDResult{}, err
	}
	path, query, err := client.RelativeNext(answer.Next.URL)
	if err != nil {
		return USDResult{}, err
	}
	result := USDResult{Flow: answer.Flow, Format: answer.Format, FileCount: len(plan.Files)}

	if answer.Flow == gateway.FlowSingle {
		log.Info("The gateway takes this upload in one request")
		if seg := gateway.RouteSegments(path); len(seg) != 3 || seg[0] != "objects" || seg[1] == "" || seg[2] != plan.Mesh {
			return result, fmt.Errorf("the gateway answered the route %s for this upload; expected %s", path, UploadPath(sceneID, plan.Mesh))
		}
		if _, err := client.PostMultipart(ctx, path, query, plan.Parts, progress); err != nil {
			return result, err
		}
		progress.Done()
		log.Info("Uploaded object %s to scene %s version %d", plan.Mesh, sceneID, versionNumber)
		return result, nil
	}

	result.UploadID, result.ThumbnailSkipped = answer.UploadID, true
	limits := answer.Limits
	if opts.Limits.RecommendedBatchBytes > 0 {
		limits.RecommendedBatchBytes = opts.Limits.RecommendedBatchBytes
	}
	if opts.Limits.RecommendedBatchFiles > 0 {
		limits.RecommendedBatchFiles = opts.Limits.RecommendedBatchFiles
	}
	batches := usd.Batches(plan.Local.Files, limits.RecommendedBatchFiles, limits.RecommendedBatchBytes)
	result.Batches = len(batches)
	log.Info("The gateway takes this upload in %d batches as upload %s of scene %s version %d", len(batches), answer.UploadID, sceneID, versionNumber)
	parallel := opts.Parallel
	if parallel < 1 {
		parallel = usd.DefaultParallel
	}
	if _, err := usd.SendBatches(ctx, client, answer.UploadID, path, query, batches, parallel, log, progress); err != nil {
		return result, err
	}
	progress.Done()
	log.Info("Upload %s is complete; object %s of scene %s version %d is being converted", answer.UploadID, plan.Mesh, sceneID, versionNumber)
	log.Warn("A batched upload carries no %s; the object has no thumbnail until one is set", ThumbnailFileName)
	return result, nil
}
