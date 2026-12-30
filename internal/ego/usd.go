package ego

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/gateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/ui"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/usd"
)

// USDPlan is an OpenUSD egocentric model directory as read locally. Files is
// the list a start carries, ego.json included; Parts is the request body:
// the files under field file, then the uploadManifest field.
type USDPlan struct {
	Dir         string
	Slot        string
	Local       *usd.Plan
	HasManifest bool
	Files       []gateway.UploadFile
	Parts       []gateway.Part
	TotalBytes  int64
	Warnings    []string
}

// IsUSD reports whether dir holds an OpenUSD model.
func IsUSD(dir string) (bool, error) {
	return usd.ContainsUSD(dir)
}

// PlanUSD reads dir as an OpenUSD model for slot. A tree that fails the
// gateway's rules comes back as a *usd.CheckError.
func PlanUSD(dir, slot string) (*USDPlan, error) {
	if err := ValidateSlot(slot); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	local, err := usd.PlanDir(abs, usd.Options{Kind: usd.Ego})
	if err != nil {
		return nil, err
	}
	p := &USDPlan{Dir: abs, Slot: slot, Local: local, Warnings: local.Warnings, Files: usd.StartFiles(local), TotalBytes: local.TotalBytes}
	if !isKnownSlot(slot) {
		p.Warnings = append(p.Warnings, fmt.Sprintf("slot %q is not one of the known slots %s", slot, strings.Join(KnownSlots, ", ")))
	}
	for _, f := range local.Files {
		if f.Path == ManifestFileName {
			if f.Size > maxManifestBytes {
				return nil, fmt.Errorf("%s is %d bytes; the limit is 64 KiB (%d bytes)", f.Path, f.Size, maxManifestBytes)
			}
			p.HasManifest = true
		}
	}
	p.Parts = append(p.Parts, local.Parts("file")...)
	for i := range p.Parts {
		if p.Parts[i].Filename == ManifestFileName {
			p.Parts[i].ContentType = "application/json"
		}
	}
	p.Parts = append(p.Parts, usd.ManifestPart(local.Entries()))
	return p, nil
}

// StartRequest is the body of the start for plan into version versionNumber
// of scene sceneID.
func (p *USDPlan) StartRequest(sceneID string, versionNumber int, sdkVersion string) gateway.StartRequest {
	return gateway.StartRequest{
		Target:     gateway.Target{Kind: "ego", SceneID: sceneID, Version: versionNumber, Key: p.Slot},
		SDKVersion: sdkVersion,
		Files:      p.Files,
	}
}

// UploadUSD starts the upload and sends the files to the slot's route in
// one request: the gateway never batches an egocentric model, and refuses
// the upload with a batched answer. Model is the root file's name as the
// gateway stores it, <slot>.<extension>.
func UploadUSD(ctx context.Context, client *gateway.Client, plan *USDPlan, sceneID string, versionNumber int, sdkVersion string, log *ui.Logger, progress *ui.Progress) (UploadResult, error) {
	if log == nil {
		log = ui.New(io.Discard, ui.Options{})
	}
	defer progress.Abort()
	req := plan.StartRequest(sceneID, versionNumber, sdkVersion)
	answer, err := usd.Start(ctx, client, req, "", log)
	if err != nil {
		return UploadResult{}, err
	}
	if answer.Flow != gateway.FlowSingle {
		return UploadResult{}, fmt.Errorf("the gateway answered the %s flow for an egocentric model; it takes one in a single request only", answer.Flow)
	}
	path, query, err := client.RelativeNext(answer.Next.URL)
	if err != nil {
		return UploadResult{}, err
	}
	if seg := gateway.RouteSegments(path); len(seg) != 4 || seg[0] != "scenes" || seg[1] == "" || seg[2] != "egos" || seg[3] != plan.Slot {
		return UploadResult{}, fmt.Errorf("the gateway answered the route %s for this upload; expected %s", path, SlotPath(sceneID, plan.Slot))
	}
	if _, err := client.PostMultipart(ctx, path, query, plan.Parts, progress); err != nil {
		return UploadResult{}, err
	}
	progress.Done()
	result := UploadResult{Slot: plan.Slot, Model: plan.Slot + "." + usd.ExtensionOf(plan.Local.Root.Path), FileCount: len(plan.Files)}
	log.Info("Uploaded %s as %s to slot %s of scene %s version %d", plan.Local.Root.Path, result.Model, plan.Slot, sceneID, versionNumber)
	return result, nil
}
