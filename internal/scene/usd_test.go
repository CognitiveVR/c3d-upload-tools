package scene

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/fakegateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/gateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/usd"
)

// copyTree copies testdata/<name> with its subdirectories into a fresh
// temporary directory.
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

// addLayers writes n small layers under Props so the fake's lowered
// thresholds make the upload batched.
func addLayers(t *testing.T, dir string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		path := filepath.Join(dir, "Props", fmt.Sprintf("layer_%02d.usda", i))
		if err := os.WriteFile(path, []byte(fmt.Sprintf("#usda 1.0\n# layer %d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func finalizedUSD(t *testing.T, dir, name string) *USDUploadPlan {
	t.Helper()
	local, err := PlanUSD(dir)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := FinalizeUSD(local, name, "cli-go-v0.0.0-test")
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func noSleepClient(t *testing.T, fake *fakegateway.Server) *gateway.Client {
	t.Helper()
	client := gateway.New(fake.URL(), fake.Key(), "test", nil, gateway.WithSleep(func(context.Context, time.Duration) error { return nil }))
	client.MarkPreflighted()
	return client
}

func batchedFake(t *testing.T) *fakegateway.Server {
	t.Helper()
	fake := fakegateway.New(t)
	fake.SetBatchedThresholds(2, 1<<30, 500<<20)
	return fake
}

func partNames(r fakegateway.Recorded) []string {
	var names []string
	for _, p := range r.Parts {
		names = append(names, p.Field+":"+p.Filename)
	}
	return names
}

func TestPlanUSDKeepsTheScreenshotAndSettingsApart(t *testing.T) {
	dir := copyTree(t, "scene-usd")
	writeFile(t, dir, "settings.json", `{"sceneName":"Kept","scale":2,"extra":true}`)
	plan, err := PlanUSD(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := usd.Paths(plan.Local.Files); !slices.Equal(got, []string{"Materials/Textures/base.png", "Props/Shield.usda", "Root.usda"}) {
		t.Errorf("files = %v", got)
	}
	if filepath.Base(plan.Screenshot) != "screenshot.png" || plan.Existing == nil || plan.Existing.SceneName != "Kept" {
		t.Errorf("screenshot %q existing %+v", plan.Screenshot, plan.Existing)
	}
	if plan.TotalBytes() != plan.Local.TotalBytes+fileSize(t, plan.Screenshot) {
		t.Errorf("TotalBytes = %d", plan.TotalBytes())
	}
	upload, err := FinalizeUSD(plan, "", "cli-go-vtest")
	if err != nil {
		t.Fatal(err)
	}
	if upload.SceneName != "Kept" || upload.Settings.Scale != 2 || !bytes.Contains(upload.SettingsBytes, []byte(`"extra": true`)) {
		t.Errorf("settings = %s", upload.SettingsBytes)
	}
	if len(upload.Files) != 3 || upload.Files[2].Path != "Root.usda" {
		t.Errorf("start files = %+v", upload.Files)
	}
	req := upload.StartRequest("")
	if req.Target.Kind != "scene" || req.Target.SceneID != "" || req.SceneName != "Kept" || req.Scale != 2 || req.SDKVersion != "cli-go-vtest" {
		t.Errorf("start request = %+v", req)
	}
	if _, err := os.Stat(filepath.Join(dir, "screenshot")); err == nil {
		t.Fatal("fixture has a screenshot directory; the test expects none")
	}
}

func TestPlanUSDNeedsAScreenshotAndRefusesABadTree(t *testing.T) {
	dir := copyTree(t, "scene-usd")
	if err := os.Remove(filepath.Join(dir, "screenshot.png")); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanUSD(dir); err == nil || !strings.Contains(err.Error(), "screenshot.png is missing") {
		t.Errorf("missing screenshot: %v", err)
	}
	dir = copyTree(t, "scene-usd")
	writeFile(t, dir, "Second.usda", "#usda 1.0")
	_, err := PlanUSD(dir)
	var check *usd.CheckError
	if !errors.As(err, &check) || len(check.Findings.List) != 1 || check.Findings.List[0].Code != usd.MultipleModels {
		t.Errorf("two roots: %v", err)
	}
}

func TestUploadUSDSingleFlowPostsPathsAndTheManifest(t *testing.T) {
	fastPolling(t)
	fake := fakegateway.New(t)
	plan := finalizedUSD(t, copyTree(t, "scene-usd"), "USD Scene")
	log, logs := testLogger()

	result, err := UploadUSD(context.Background(), newClient(t, fake), plan, "", 0, USDOptions{}, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Flow != "single" || result.Format != "usd" || !result.Created || result.SceneID == "" || result.VersionNumber != 1 || result.FileCount != 3 || result.UploadID != "" || result.Batches != 0 {
		t.Errorf("result = %+v", result)
	}
	sent := posts(fake)
	if len(sent) != 2 || sent[0].Path != "/v0/uploads" || sent[1].Path != "/v0/scenes" {
		t.Fatalf("POSTs = %v", sent)
	}
	if sent[0].Header.Get(gateway.IdempotencyKeyHeader) == "" {
		t.Error("the start carries no Idempotency-Key")
	}
	want := []string{"file:Materials/Textures/base.png", "file:Props/Shield.usda", "file:Root.usda", "file:settings.json", "uploadManifest:", "screenshot:screenshot.png"}
	if got := partNames(sent[1]); !slices.Equal(got, want) {
		t.Errorf("parts = %v, want %v", got, want)
	}
	var manifest struct {
		Files []usd.FileEntry `json:"files"`
	}
	if err := json.Unmarshal(sent[1].Parts[4].Body, &manifest); err != nil || len(manifest.Files) != 5 || manifest.Files[3].Path != "settings.json" || manifest.Files[4].Path != "screenshot.png" {
		t.Errorf("uploadManifest = %s (%v)", sent[1].Parts[4].Body, err)
	}
	for i, p := range sent[1].Parts[:4] {
		if p.Size != manifest.Files[i].Size || p.Size == 0 {
			t.Errorf("part %s is %d bytes, manifest says %d", p.Filename, p.Size, manifest.Files[i].Size)
		}
	}
	if got := readSettings(t, plan.Local.Dir()); !bytes.Equal(got, plan.SettingsBytes) {
		t.Errorf("settings.json = %q", got)
	}
	if !strings.Contains(logs.String(), "one request") {
		t.Errorf("logs = %q", logs.String())
	}
}

func TestUploadUSDSingleFlowOfAnExistingSceneWaitsForTheVersion(t *testing.T) {
	fastPolling(t)
	fake := fakegateway.New(t)
	fake.AddScene(fakegateway.Scene{ID: testSceneID, SceneName: "Lobby", Versions: []fakegateway.Version{{ID: 1, VersionNumber: 1}}})
	plan := finalizedUSD(t, copyTree(t, "scene-usd"), "Lobby")
	result, err := UploadUSD(context.Background(), newClient(t, fake), plan, testSceneID, 1, USDOptions{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Created || result.SceneID != testSceneID || result.VersionNumber != 2 {
		t.Errorf("result = %+v", result)
	}
	start := fake.Requests()[0]
	if !strings.Contains(string(start.Body), `"sceneId":"`+testSceneID+`"`) || strings.Contains(string(start.Body), `"version"`) {
		t.Errorf("start body = %s", start.Body)
	}
	if sent := posts(fake); sent[1].Path != "/v0/scenes/"+testSceneID {
		t.Errorf("upload went to %s", sent[1].Path)
	}
}

func TestUploadUSDSingleFlowFailureReportsNoResult(t *testing.T) {
	fake := fakegateway.New(t)
	fake.FailRoute("POST /v0/scenes", http.StatusInternalServerError, "", nil)
	plan := finalizedUSD(t, copyTree(t, "scene-usd"), "Lobby")
	result, err := UploadUSD(context.Background(), noSleepClient(t, fake), plan, "", 0, USDOptions{}, nil, nil)
	if err == nil || result.SceneID != "" || result.Flow != "" || result.VersionNumber != 0 {
		t.Errorf("result = %+v, err = %v", result, err)
	}
}

func TestUploadUSDSingleFlowDroppedPartIsReported(t *testing.T) {
	fake := fakegateway.New(t)
	fake.DropPart("Props/Shield.usda")
	plan := finalizedUSD(t, copyTree(t, "scene-usd"), "USD Scene")
	_, err := UploadUSD(context.Background(), newClient(t, fake), plan, "", 0, USDOptions{}, nil, nil)
	var gerr *gateway.Error
	if !errors.As(err, &gerr) || gerr.StatusCode != 400 || !strings.Contains(gerr.UserMessage(), "Props/Shield.usda") {
		t.Errorf("err = %v", err)
	}
	assertNoSettings(t, plan.Local.Dir())
}

func TestUploadUSDBatchedFlowSendsEveryFileOnceThenTheScreenshot(t *testing.T) {
	fake := batchedFake(t)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 4)
	plan := finalizedUSD(t, dir, "Big Scene")
	log, logs := testLogger()

	result, err := UploadUSD(context.Background(), newClient(t, fake), plan, "", 0, USDOptions{Parallel: 1, Limits: gateway.Limits{RecommendedBatchFiles: 3}}, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Flow != "batched" || !result.Created || result.SceneID == "" || result.VersionNumber != 1 || result.UploadID == "" || result.FileCount != 7 || result.Batches != 3 || result.ScreenshotFailed {
		t.Errorf("result = %+v", result)
	}
	uploads := fake.BatchedUploads()
	if len(uploads) != 1 || !uploads[0].Completed || uploads[0].Kind != "scene" || len(uploads[0].Batches) != 3 {
		t.Fatalf("uploads = %+v", uploads)
	}
	var sent []string
	for _, b := range uploads[0].Batches {
		sent = append(sent, b...)
	}
	slices.Sort(sent)
	if want := usd.Paths(plan.Local.Local.Files); !slices.Equal(sent, want) {
		t.Errorf("sent %v, want %v", sent, want)
	}
	var paths []string
	for _, r := range fake.Requests() {
		paths = append(paths, r.Method+" "+r.Path)
	}
	screenshot := "POST /v0/scenes/" + result.SceneID + "/screenshot"
	if paths[len(paths)-1] != screenshot || slices.Contains(paths, "GET /v0/scenes/"+result.SceneID) {
		t.Errorf("requests = %v; want the screenshot last and no version polling", paths)
	}
	last := fake.Requests()[len(paths)-1]
	if last.Query.Get("version") != "1" || len(last.Parts) != 1 || last.Parts[0].Field != "screenshot" {
		t.Errorf("screenshot request = %+v", last)
	}
	if got := readSettings(t, dir); !bytes.Equal(got, plan.SettingsBytes) {
		t.Errorf("settings.json = %q", got)
	}
	if !strings.Contains(logs.String(), "3 batches") || !strings.Contains(logs.String(), "is complete") {
		t.Errorf("logs = %q", logs.String())
	}
}

func TestUploadUSDBatchedFlowOfAnExistingSceneUsesTheStartsVersion(t *testing.T) {
	fake := batchedFake(t)
	fake.AddScene(fakegateway.Scene{ID: testSceneID, SceneName: "Lobby", Versions: []fakegateway.Version{{ID: 1, VersionNumber: 3}}})
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 2)
	plan := finalizedUSD(t, dir, "Lobby")
	result, err := UploadUSD(context.Background(), newClient(t, fake), plan, testSceneID, 3, USDOptions{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Created || result.SceneID != testSceneID || result.VersionNumber != 4 || result.Flow != "batched" {
		t.Errorf("result = %+v", result)
	}
	if fake.Requests()[len(fake.Requests())-1].Query.Get("version") != "4" {
		t.Error("screenshot went to the wrong version")
	}
}

func TestUploadUSDBatchedParallelKeepsAtMostParallelInFlight(t *testing.T) {
	fake := batchedFake(t)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 12)
	plan := finalizedUSD(t, dir, "Big Scene")
	// Each batch answer is held briefly so batches overlap.
	for i := 0; i < 20; i++ {
		fake.Delay(20 * time.Millisecond)
	}
	result, err := UploadUSD(context.Background(), newClient(t, fake), plan, "", 0, USDOptions{Parallel: 3, Limits: gateway.Limits{RecommendedBatchFiles: 2}}, nil, nil)
	if err != nil || result.Batches != 8 {
		t.Errorf("result = %+v, err %v", result, err)
	}
	uploads := fake.BatchedUploads()
	if len(uploads) != 1 || !uploads[0].Completed || len(uploads[0].Batches) != 8 {
		t.Errorf("uploads = %+v", uploads)
	}
}

func TestUploadUSDBatchedRetriesAFailedFinish(t *testing.T) {
	fake := batchedFake(t)
	fake.FailBatchOnce(http.StatusServiceUnavailable, "FINISH_FAILED")
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 2)
	plan := finalizedUSD(t, dir, "Big Scene")
	client := noSleepClient(t, fake)
	log, logs := testLogger()
	result, err := UploadUSD(context.Background(), client, plan, "", 0, USDOptions{Parallel: 1, Limits: gateway.Limits{RecommendedBatchFiles: 100}}, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	puts := 0
	for _, r := range fake.Requests() {
		if r.Method == http.MethodPut {
			puts++
		}
	}
	if puts != 2 || result.Batches != 1 || !fake.BatchedUploads()[0].Completed {
		t.Errorf("puts %d result %+v", puts, result)
	}
	if !strings.Contains(logs.String(), "could not finish the upload; sending it again") {
		t.Errorf("logs = %q", logs.String())
	}
}

func TestUploadUSDBatchedRefusedBatchStopsAndKeepsTheUploadID(t *testing.T) {
	fake := batchedFake(t)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 2)
	plan := finalizedUSD(t, dir, "Big Scene")
	// The gateway lists the size the plan read; the file changes afterwards.
	if err := os.WriteFile(filepath.Join(dir, "Root.usda"), []byte("#usda 1.0\n# grown after planning\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := UploadUSD(context.Background(), newClient(t, fake), plan, "", 0, USDOptions{Parallel: 1, Limits: gateway.Limits{RecommendedBatchFiles: 1}}, nil, nil)
	var batch *usd.BatchError
	var gerr *gateway.Error
	if !errors.As(err, &batch) || !errors.As(err, &gerr) || gerr.Kind != gateway.LocalFile {
		t.Fatalf("err = %v", err)
	}
	if result.UploadID == "" || result.SceneID == "" || result.Flow != "batched" {
		t.Errorf("result = %+v", result)
	}
	if fake.BatchedUploads()[0].Completed {
		t.Error("upload completed")
	}
	assertNoSettings(t, dir)
	for _, r := range fake.Requests() {
		if strings.HasSuffix(r.Path, "/screenshot") {
			t.Error("screenshot sent after a failed upload")
		}
	}
}

func TestUploadUSDBatchedSizeMismatchIsExitFour(t *testing.T) {
	fake := batchedFake(t)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 2)
	plan := finalizedUSD(t, dir, "Big Scene")
	// A part the gateway sees with another size: the fake compares with
	// the listed size; make the plan lie by editing the list.
	plan.Files[0].Size++
	_, err := UploadUSD(context.Background(), newClient(t, fake), plan, "", 0, USDOptions{Parallel: 1}, nil, nil)
	var gerr *gateway.Error
	if !errors.As(err, &gerr) || gerr.Code != "FILE_SIZE_MISMATCH" || gateway.ExitCode(err) != 4 {
		t.Errorf("err = %v", err)
	}
}

func TestUploadUSDBatchedStartRetriesWhileInProgress(t *testing.T) {
	fake := batchedFake(t)
	fake.FailStartOnce(http.StatusConflict, "START_IN_PROGRESS")
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 2)
	plan := finalizedUSD(t, dir, "Big Scene")
	client := noSleepClient(t, fake)
	if _, err := UploadUSD(context.Background(), client, plan, "", 0, USDOptions{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	starts := 0
	var keys []string
	for _, r := range fake.Requests() {
		if r.Path == "/v0/uploads" {
			starts++
			keys = append(keys, r.Header.Get(gateway.IdempotencyKeyHeader))
		}
	}
	if starts != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Errorf("starts %d keys %v", starts, keys)
	}
}

func TestUploadUSDBatchedInterruptedMidWay(t *testing.T) {
	fake := batchedFake(t)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 4)
	plan := finalizedUSD(t, dir, "Big Scene")
	ctx, cancel := context.WithCancel(context.Background())
	puts := 0
	fake.OnRoute("PUT /v0/uploads/{sceneId}/{uploadId}/files", func() {
		puts++
		if puts == 2 {
			cancel()
		}
	})
	result, err := UploadUSD(ctx, newClient(t, fake), plan, "", 0, USDOptions{Parallel: 1, Limits: gateway.Limits{RecommendedBatchFiles: 1}}, nil, nil)
	if err == nil || ctx.Err() == nil {
		t.Fatalf("err = %v", err)
	}
	if result.UploadID == "" || result.Batches != 7 {
		t.Errorf("result = %+v", result)
	}
	if fake.BatchedUploads()[0].Completed {
		t.Error("upload completed")
	}
	assertNoSettings(t, dir)
}

func TestUploadUSDBatchedScreenshotFailureIsAWarning(t *testing.T) {
	fake := batchedFake(t)
	fake.FailRoute("POST /v0/scenes/{sceneId}/screenshot", http.StatusInternalServerError, "boom", nil)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 2)
	plan := finalizedUSD(t, dir, "Big Scene")
	log, logs := testLogger()
	result, err := UploadUSD(context.Background(), newClient(t, fake), plan, "", 0, USDOptions{}, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !result.ScreenshotFailed || !strings.Contains(logs.String(), "screenshot could not be set") {
		t.Errorf("result %+v logs %q", result, logs.String())
	}
	if got := readSettings(t, dir); !bytes.Equal(got, plan.SettingsBytes) {
		t.Error("settings.json not written")
	}
}

func TestUploadUSDRefusesANextURLOffTheExpectedRoute(t *testing.T) {
	client := gateway.New("https://data.c3ddev.com/v0", "k", "test", nil)
	if _, _, err := client.RelativeNext("https://other.example/v0/scenes"); err == nil {
		t.Error("another host accepted")
	}
	for _, tc := range []struct {
		path     string
		newScene bool
		want     bool
	}{
		{"/scenes", true, true},
		{"/scenes/p12-abc", true, false},
		{"/scenes/p12-abc", false, true},
		{"/scenes", false, false},
		{"/scenes/abc/egos/head", false, false},
		{"/objects/abc", false, false},
	} {
		if got := isSceneRoute(tc.path, tc.newScene); got != tc.want {
			t.Errorf("isSceneRoute(%q, new=%v) = %v", tc.path, tc.newScene, got)
		}
	}
}

func TestUploadUSDSingleFlowFollowsTheGatewaysSceneID(t *testing.T) {
	fastPolling(t)
	fake := fakegateway.New(t)
	fake.AddScene(fakegateway.Scene{ID: "p12-" + testSceneID, SDKFacingID: testSceneID, SceneName: "Lobby", Versions: []fakegateway.Version{{ID: 1, VersionNumber: 1}}})
	plan := finalizedUSD(t, copyTree(t, "scene-usd"), "Lobby")
	result, err := UploadUSD(context.Background(), newClient(t, fake), plan, testSceneID, 1, USDOptions{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.SceneID != testSceneID || result.VersionNumber != 2 {
		t.Errorf("result = %+v", result)
	}
	if sent := posts(fake); sent[1].Path != "/v0/scenes/p12-"+testSceneID {
		t.Errorf("upload went to %s", sent[1].Path)
	}
}

func TestUploadUSDBatchedRefusesToReplayACompletedUpload(t *testing.T) {
	fake := batchedFake(t)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 2)
	plan := finalizedUSD(t, dir, "Big Scene")
	client := newClient(t, fake)
	first, err := UploadUSD(context.Background(), client, plan, "", 0, USDOptions{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = UploadUSD(context.Background(), client, plan, "", 0, USDOptions{}, nil, nil)
	var completed *usd.CompletedError
	if !errors.As(err, &completed) || completed.UploadID != first.UploadID || completed.SceneID != first.SceneID || completed.Version != 1 {
		t.Fatalf("repeat: %v", err)
	}
	if n := len(fake.BatchedUploads()); n != 1 {
		t.Errorf("%d uploads, want the first alone", n)
	}

	// A file edited in place gets a new key, so the gateway starts afresh.
	later := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(dir, "Root.usda"), later, later); err != nil {
		t.Fatal(err)
	}
	plan = finalizedUSD(t, dir, "Big Scene")
	second, err := UploadUSD(context.Background(), client, plan, "", 0, USDOptions{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if second.UploadID == first.UploadID || len(fake.BatchedUploads()) != 2 {
		t.Errorf("second = %+v, uploads %d", second, len(fake.BatchedUploads()))
	}
}

func TestSendBatchesAcceptsAnUploadTheGatewayFinishedEarlier(t *testing.T) {
	fake := batchedFake(t)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 2)
	plan := finalizedUSD(t, dir, "Big Scene")
	client := newClient(t, fake)
	first, err := UploadUSD(context.Background(), client, plan, "", 0, USDOptions{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// the answer to the last batch was lost and the batch is sent again
	path := "/uploads/" + first.SceneID + "/" + first.UploadID + "/files"
	answer, err := usd.SendBatches(context.Background(), client, first.UploadID, path, url.Values{"version": {"1"}}, [][]usd.LocalFile{plan.Local.Local.Files}, 1, nil, nil)
	if err != nil || !answer.Completed || answer.Stored != 0 {
		t.Errorf("answer = %+v, err = %v", answer, err)
	}
}

func TestUploadUSDBatchedResumesAfterAnInterruption(t *testing.T) {
	fake := batchedFake(t)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 4)
	plan := finalizedUSD(t, dir, "Big Scene")
	ctx, cancel := context.WithCancel(context.Background())
	puts := 0
	fake.OnRoute("PUT /v0/uploads/{sceneId}/{uploadId}/files", func() {
		puts++
		if puts == 3 {
			cancel()
		}
	})
	opts := USDOptions{Parallel: 1, Limits: gateway.Limits{RecommendedBatchFiles: 1}}
	interrupted, err := UploadUSD(ctx, newClient(t, fake), plan, "", 0, opts, nil, nil)
	if err == nil {
		t.Fatal("not interrupted")
	}

	// the same files again: the start replays the upload, and every batch is
	// sent again; the ones the gateway already holds answer stored 0 once the
	// upload is complete
	result, err := UploadUSD(context.Background(), newClient(t, fake), plan, "", 0, opts, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	uploads := fake.BatchedUploads()
	if result.UploadID != interrupted.UploadID || len(uploads) != 1 || !uploads[0].Completed || result.VersionNumber != 1 {
		t.Errorf("result = %+v, uploads = %+v", result, uploads)
	}
	if got := readSettings(t, dir); !bytes.Equal(got, plan.SettingsBytes) {
		t.Errorf("settings.json = %q", got)
	}
}

func TestUploadUSDBatchedGivesUpOnAFinishThatNeverEnds(t *testing.T) {
	fake := batchedFake(t)
	fake.HoldFinish(100)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 2)
	plan := finalizedUSD(t, dir, "Big Scene")
	puts := 0
	fake.OnRoute("PUT /v0/uploads/{sceneId}/{uploadId}/files", func() { puts++ })
	result, err := UploadUSD(context.Background(), noSleepClient(t, fake), plan, "", 0, USDOptions{Parallel: 1}, nil, nil)
	var finishing *usd.FinishingError
	if !errors.As(err, &finishing) || finishing.UploadID != result.UploadID || result.UploadID == "" {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	if puts < 10 || puts > 40 {
		t.Errorf("%d PUTs", puts)
	}
	assertNoSettings(t, dir)
}

func TestSendBatchesStopsDispatchWhenAFinishNeverEnds(t *testing.T) {
	fake := batchedFake(t)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 2)
	plan := finalizedUSD(t, dir, "Big Scene")
	client := noSleepClient(t, fake)
	first, err := UploadUSD(context.Background(), client, plan, "", 0, USDOptions{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// every file is stored; the gateway answers finishing to each PUT, so
	// the first batch gives up and the others must not be waited for
	fake.HoldFinish(100)
	fake.BatchedUploads()
	path := "/uploads/" + first.SceneID + "/" + first.UploadID + "/files"
	var batches [][]usd.LocalFile
	for _, f := range plan.Local.Local.Files {
		batches = append(batches, []usd.LocalFile{f})
	}
	done := make(chan error, 1)
	go func() {
		_, err := usd.SendBatches(context.Background(), client, first.UploadID, path, url.Values{"version": {"1"}}, batches, 1, nil, nil)
		done <- err
	}()
	select {
	case err := <-done:
		var finishing *usd.FinishingError
		if !errors.As(err, &finishing) {
			t.Errorf("err = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("SendBatches did not return: dispatch waits for a worker that gave up")
	}
}

func TestUploadUSDBatchedWaitsWhileTheGatewayFinishes(t *testing.T) {
	fake := batchedFake(t)
	fake.HoldFinish(1)
	dir := copyTree(t, "scene-usd")
	addLayers(t, dir, 2)
	plan := finalizedUSD(t, dir, "Big Scene")
	puts := 0
	fake.OnRoute("PUT /v0/uploads/{sceneId}/{uploadId}/files", func() { puts++ })
	result, err := UploadUSD(context.Background(), noSleepClient(t, fake), plan, "", 0, USDOptions{Parallel: 1}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// the one batch was answered finishing, then sent again and found complete
	if !fake.BatchedUploads()[0].Completed || result.UploadID == "" || puts != 2 {
		t.Errorf("result = %+v, %d PUTs", result, puts)
	}
}
