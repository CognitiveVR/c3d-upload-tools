package object

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/fakegateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/gateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/usd"
)

// copyTree copies testdata/<name> with its subdirectories.
func copyTree(t *testing.T, name string) string {
	t.Helper()
	src := filepath.Join("..", "..", "testdata", name)
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func addLayers(t *testing.T, dir string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		path := filepath.Join(dir, "Textures", fmt.Sprintf("layer_%02d.usda", i))
		if err := os.WriteFile(path, []byte(fmt.Sprintf("#usda 1.0\n# %d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func usdFake(t *testing.T) (*fakegateway.Server, *gateway.Client) {
	t.Helper()
	fake := fakegateway.New(t)
	fake.AddScene(fakegateway.Scene{ID: "scene-1", SDKFacingID: "scene-1", Versions: []fakegateway.Version{{ID: 1, VersionNumber: 1}, {ID: 2, VersionNumber: 2}}})
	return fake, newClient(t, fake)
}

func TestPlanUSDListsTheFilesAndKeepsTheThumbnailOutOfTheList(t *testing.T) {
	plan, err := PlanUSD(copyTree(t, "object-usd"), "shield")
	if err != nil {
		t.Fatal(err)
	}
	if got := usd.Paths(plan.Local.Files); !slices.Equal(got, []string{"Textures/shield.png", "shield.usda"}) {
		t.Errorf("files = %v", got)
	}
	if plan.Thumbnail.Name != ThumbnailFileName || plan.TotalBytes != plan.Local.TotalBytes+plan.Thumbnail.Size || len(plan.Files) != 2 {
		t.Errorf("plan = %+v", plan)
	}
	var names []string
	for _, p := range plan.Parts {
		names = append(names, p.Field+":"+p.Filename)
	}
	if want := []string{"file:Textures/shield.png", "file:shield.usda", "file:" + ThumbnailFileName, "uploadManifest:"}; !slices.Equal(names, want) {
		t.Errorf("parts = %v, want %v", names, want)
	}
	req := plan.StartRequest("scene-1", 2, "cli-go-vtest")
	if req.Target.Kind != "object" || req.Target.SceneID != "scene-1" || req.Target.Version != 2 || req.Target.ObjectID != "shield" || req.SDKVersion != "cli-go-vtest" || len(req.Files) != 2 {
		t.Errorf("start = %+v", req)
	}
}

func TestPlanUSDNeedsTheThumbnailAndAValidName(t *testing.T) {
	dir := copyTree(t, "object-usd")
	if err := os.Remove(filepath.Join(dir, ThumbnailFileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanUSD(dir, "shield"); err == nil || !strings.Contains(err.Error(), ThumbnailFileName+" is missing") {
		t.Errorf("missing thumbnail: %v", err)
	}
	if _, err := PlanUSD(copyTree(t, "object-usd"), "../x"); err == nil || !strings.Contains(err.Error(), "invalid object filename") {
		t.Errorf("bad name: %v", err)
	}
}

func TestUploadUSDSingleFlowPostsToTheObjectRouteWithTheManifest(t *testing.T) {
	fake, client := usdFake(t)
	plan, err := PlanUSD(copyTree(t, "object-usd"), "shield")
	if err != nil {
		t.Fatal(err)
	}
	result, err := UploadUSD(context.Background(), client, plan, "scene-1", 2, USDOptions{SDKVersion: "cli-go-vtest"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Flow != "single" || result.Format != "usd" || result.FileCount != 2 || result.UploadID != "" || result.ThumbnailSkipped {
		t.Errorf("result = %+v", result)
	}
	reqs := fake.Requests()
	if len(reqs) != 2 || reqs[0].Path != "/v0/uploads" || reqs[1].Path != "/v0/objects/scene-1/shield" || reqs[1].Query.Get("version") != "2" {
		t.Fatalf("requests = %+v", reqs)
	}
	if len(reqs[1].Parts) != 4 || reqs[1].Parts[1].Filename != "shield.usda" || reqs[1].Parts[2].Filename != ThumbnailFileName || reqs[1].Parts[3].Field != "uploadManifest" {
		t.Errorf("parts = %+v", reqs[1].Parts)
	}
	var manifest struct {
		Files []usd.FileEntry `json:"files"`
	}
	if err := json.Unmarshal(reqs[1].Parts[3].Body, &manifest); err != nil || len(manifest.Files) != 3 || manifest.Files[2].Path != ThumbnailFileName {
		t.Errorf("uploadManifest = %s", reqs[1].Parts[3].Body)
	}
}

func TestUploadUSDSingleFlowTakesAnEscapedMeshNameAndTheGatewaysSceneID(t *testing.T) {
	fake := fakegateway.New(t)
	fake.AddScene(fakegateway.Scene{ID: "p12-scene-1", SDKFacingID: "scene-1", Versions: []fakegateway.Version{{ID: 1, VersionNumber: 1}}})
	client := newClient(t, fake)
	plan, err := PlanUSD(copyTree(t, "object-usd"), "Blue Shield (v2)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UploadUSD(context.Background(), client, plan, "scene-1", 1, USDOptions{SDKVersion: "cli-go-vtest"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	reqs := fake.Requests()
	if len(reqs) != 2 || reqs[1].Path != "/v0/objects/p12-scene-1/Blue Shield (v2)" || reqs[1].RawPath != "/v0/objects/p12-scene-1/Blue%20Shield%20%28v2%29" {
		t.Fatalf("requests = %+v", reqs)
	}
}

func TestUploadUSDBatchedFlowSendsBatchesAndSkipsTheThumbnail(t *testing.T) {
	fake, client := usdFake(t)
	fake.SetBatchedThresholds(2, 1<<30, 500<<20)
	dir := copyTree(t, "object-usd")
	addLayers(t, dir, 3)
	plan, err := PlanUSD(dir, "shield")
	if err != nil {
		t.Fatal(err)
	}
	result, err := UploadUSD(context.Background(), client, plan, "scene-1", 1, USDOptions{Parallel: 2, Limits: gateway.Limits{RecommendedBatchFiles: 2}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Flow != "batched" || result.UploadID == "" || result.FileCount != 5 || result.Batches != 3 || !result.ThumbnailSkipped {
		t.Errorf("result = %+v", result)
	}
	uploads := fake.BatchedUploads()
	if len(uploads) != 1 || !uploads[0].Completed || uploads[0].Kind != "object" || uploads[0].ObjectName != "shield" || uploads[0].Version != 1 {
		t.Fatalf("uploads = %+v", uploads)
	}
	for _, r := range fake.Requests() {
		for _, p := range r.Parts {
			if p.Filename == ThumbnailFileName {
				t.Error("thumbnail sent in a batched upload")
			}
		}
	}
}

func TestUploadUSDUnknownVersionIsNotFound(t *testing.T) {
	_, client := usdFake(t)
	plan, err := PlanUSD(copyTree(t, "object-usd"), "shield")
	if err != nil {
		t.Fatal(err)
	}
	_, err = UploadUSD(context.Background(), client, plan, "scene-1", 9, USDOptions{}, nil, nil)
	var gerr *gateway.Error
	if !errors.As(err, &gerr) || gerr.StatusCode != http.StatusNotFound || gateway.ExitCode(err) != 3 {
		t.Errorf("err = %v", err)
	}
}
