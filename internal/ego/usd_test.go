package ego

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/fakegateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/gateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/usd"
)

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

func TestPlanUSDListsEgoJSONAsAFile(t *testing.T) {
	plan, err := PlanUSD(copyTree(t, "ego-usd"), "head")
	if err != nil {
		t.Fatal(err)
	}
	if got := usd.Paths(plan.Local.Files); !slices.Equal(got, []string{"Textures/skin.png", "ego.json", "head.usda"}) {
		t.Errorf("files = %v", got)
	}
	if !plan.HasManifest || plan.TotalBytes != plan.Local.TotalBytes || len(plan.Files) != 3 || len(plan.Parts) != 4 {
		t.Errorf("plan = %+v", plan)
	}
	if plan.Parts[1].Filename != ManifestFileName || plan.Parts[1].ContentType != "application/json" || plan.Parts[3].Field != "uploadManifest" {
		t.Errorf("parts = %+v", plan.Parts)
	}
	req := plan.StartRequest("s", 3, "cli-go-vtest")
	if req.Target.Kind != "ego" || req.Target.Key != "head" || req.Target.Version != 3 || len(req.Files) != 3 {
		t.Errorf("start = %+v", req)
	}
	custom, err := PlanUSD(copyTree(t, "ego-usd"), "hat")
	if err != nil || len(custom.Warnings) != 1 || !strings.Contains(custom.Warnings[0], "not one of the known slots") {
		t.Errorf("custom slot: %+v %v", custom, err)
	}
}

func TestPlanUSDRefusesABigEgoJSONAndABadSlot(t *testing.T) {
	dir := copyTree(t, "ego-usd")
	if err := os.WriteFile(filepath.Join(dir, ManifestFileName), make([]byte, maxManifestBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanUSD(dir, "head"); err == nil || !strings.Contains(err.Error(), "64 KiB") {
		t.Errorf("big manifest: %v", err)
	}
	if _, err := PlanUSD(copyTree(t, "ego-usd"), "Head"); err == nil || !strings.Contains(err.Error(), "invalid slot") {
		t.Errorf("bad slot: %v", err)
	}
}

func TestUploadUSDFollowsTheGatewaysSceneID(t *testing.T) {
	fake := fakegateway.New(t)
	fake.AddScene(fakegateway.Scene{ID: "p12-" + egoSceneID, SDKFacingID: egoSceneID, Versions: []fakegateway.Version{{ID: 1, VersionNumber: 1}}})
	plan, err := PlanUSD(copyTree(t, "ego-usd"), "head")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UploadUSD(context.Background(), gateway.New(fake.URL(), fake.Key(), "test", nil), plan, egoSceneID, 1, "cli-go-vtest", nil, nil); err != nil {
		t.Fatal(err)
	}
	if reqs := fake.Requests(); len(reqs) != 2 || reqs[1].Path != "/v0/scenes/p12-"+egoSceneID+"/egos/head" {
		t.Fatalf("requests = %+v", reqs)
	}
}

func TestUploadUSDPostsToTheSlotAndNamesTheModelAfterIt(t *testing.T) {
	fake, client := egoFake(t)
	plan, err := PlanUSD(copyTree(t, "ego-usd"), "head")
	if err != nil {
		t.Fatal(err)
	}
	result, err := UploadUSD(context.Background(), client, plan, egoSceneID, 2, "cli-go-vtest", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Slot != "head" || result.Model != "head.usda" || result.FileCount != 3 {
		t.Errorf("result = %+v", result)
	}
	reqs := fake.Requests()
	if len(reqs) != 2 || reqs[0].Path != "/v0/uploads" || reqs[1].Path != "/v0/scenes/"+egoSceneID+"/egos/head" || reqs[1].Query.Get("version") != "2" {
		t.Fatalf("requests = %+v", reqs)
	}
	if !strings.Contains(string(reqs[0].Body), `"kind":"ego"`) || !strings.Contains(string(reqs[0].Body), `"key":"head"`) {
		t.Errorf("start body = %s", reqs[0].Body)
	}
	listing, err := List(context.Background(), client, egoSceneID, 2)
	if err != nil {
		t.Fatal(err)
	}
	slot, ok := listing.Find("head")
	if !ok || slot.Model != "head.usda" || len(slot.Files) != 3 || !slot.Manifest {
		t.Errorf("listed slot = %+v", slot)
	}
}
