package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/fakegateway"
)

// usdDir copies testdata/<fixture> with its subdirectories into a fresh
// temporary directory.
func usdDir(t *testing.T, fixture string) string {
	t.Helper()
	src := filepath.Join(testdataDir, fixture)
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

func addUSDLayers(t *testing.T, dir, sub string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		path := filepath.Join(dir, sub, fmt.Sprintf("layer_%02d.usda", i))
		if err := os.WriteFile(path, []byte(fmt.Sprintf("#usda 1.0\n# %d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func requestLines(fake *fakegateway.Server) []string {
	var lines []string
	for _, r := range fake.Requests() {
		lines = append(lines, r.Method+" "+r.Path)
	}
	return lines
}

func TestSceneUploadUSDSingleFlowCreatesTheScene(t *testing.T) {
	fake := startFake(t)
	dir := usdDir(t, "scene-usd")
	got := runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "USD Scene", "--format", "json")
	if got.code != 0 {
		t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
	}
	result := decodeObject(t, got.stdout)
	if result["created"] != true || result["flow"] != "single" || result["format"] != "usd" || result["fileCount"] != float64(3) || result["versionNumber"] != float64(1) || result["uploadId"] != nil {
		t.Errorf("result = %v", result)
	}
	lines := requestLines(fake)
	if len(lines) < 3 || lines[0] != "GET /v0/apiKeys/verify" || lines[1] != "POST /v0/uploads" || lines[2] != "POST /v0/scenes" {
		t.Errorf("requests = %v", lines)
	}
	sent := postsTo(fake)[1]
	var names []string
	for _, p := range sent.Parts {
		names = append(names, p.Field+":"+p.Filename)
	}
	if want := "file:Materials/Textures/base.png file:Props/Shield.usda file:Root.usda file:settings.json uploadManifest: screenshot:screenshot.png"; strings.Join(names, " ") != want {
		t.Errorf("parts = %v", names)
	}
	if !strings.Contains(string(settingsOnDisk(t, dir)), `"sceneName": "USD Scene"`) {
		t.Error("settings.json not written")
	}
	if !strings.Contains(got.stderr, "OpenUSD scene: root Root.usda, 3 files") {
		t.Errorf("stderr = %q", got.stderr)
	}
}

func TestSceneUploadUSDBatchedFlowPrintsTheUploadID(t *testing.T) {
	fake := startFake(t)
	fake.SetBatchedThresholds(2, 1<<30, 500<<20)
	fake.SetLimits(0, 0, 2)
	dir := usdDir(t, "scene-usd")
	addUSDLayers(t, dir, "Props", 3)
	got := runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "Big", "--parallel", "2", "--format", "json")
	if got.code != 0 {
		t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
	}
	result := decodeObject(t, got.stdout)
	uploads := fake.BatchedUploads()
	if len(uploads) != 1 || !uploads[0].Completed {
		t.Fatalf("uploads = %+v", uploads)
	}
	if result["flow"] != "batched" || result["uploadId"] != uploads[0].UploadID || result["sceneId"] != uploads[0].SceneID || result["batches"] != float64(3) || result["fileCount"] != float64(6) {
		t.Errorf("result = %v", result)
	}
	lines := requestLines(fake)
	if lines[len(lines)-1] != "POST /v0/scenes/"+uploads[0].SceneID+"/screenshot" {
		t.Errorf("requests = %v", lines)
	}
	if !strings.Contains(got.stderr, "3 batches") || !strings.Contains(got.stderr, "is complete") {
		t.Errorf("stderr = %q", got.stderr)
	}
	settingsOnDisk(t, dir)
}

func TestSceneUploadUSDDryRunIsOfflineAndKeyless(t *testing.T) {
	fake := startFake(t)
	t.Setenv("C3D_DEVELOPER_API_KEY", "")
	dir := usdDir(t, "scene-usd")
	got := runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "Dry", "--dry-run")
	if got.code != 0 {
		t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
	}
	if n := len(fake.Requests()); n != 0 {
		t.Errorf("fake received %d requests", n)
	}
	for _, want := range []string{"POST /uploads\n", "file  Props/Shield.usda  ", "uploadManifest    ", "Start: POST /uploads with target scene and 3 files", "Single: POST /scenes with the parts above"} {
		if !strings.Contains(got.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, got.stdout)
		}
	}
	assertNoSettingsFile(t, dir)

	got = runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "Dry", "--dry-run", "--format", "json")
	if got.code != 0 {
		t.Fatalf("json exit %d, stderr %q", got.code, got.stderr)
	}
	result := decodeObject(t, got.stdout)
	start, _ := result["start"].(map[string]any)
	if result["dryRun"] != true || result["path"] != "/uploads" || result["singleRoute"] != "/scenes" || start == nil || start["sceneName"] != "Dry" {
		t.Errorf("result = %v", result)
	}
}

func TestSceneUploadUSDCheckAsksTheGatewayAndExitsFourWhenInvalid(t *testing.T) {
	fake := startFake(t)
	dir := usdDir(t, "scene-usd")
	got := runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "Checked", "--check")
	if got.code != 0 {
		t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
	}
	if want := "Valid: true\nFlow: single\nFormat: usd\nRoot: Root.usda\nFiles: 3 ("; !strings.HasPrefix(got.stdout, want) {
		t.Errorf("stdout = %q", got.stdout)
	}
	if lines := requestLines(fake); len(lines) != 2 || lines[1] != "POST /v0/uploads/validate" {
		t.Errorf("requests = %v", lines)
	}
	assertNoSettingsFile(t, dir)

	// A file the local check accepts but the gateway's does not: the fake
	// refuses a path with a '#'. The local check refuses it too, so the
	// check is reached through a name only the gateway objects to.
	fake.FailRoute("POST /v0/uploads/validate", http.StatusOK, `{"valid":false,"errors":[{"code":"PATH_INVALID","path":"Props/Shield.usda","message":"Bad."}],"errorsTruncated":true}`, http.Header{"Content-Type": {"application/json"}})
	got = runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "Checked", "--check", "--format", "json")
	if got.code != 4 {
		t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
	}
	if result := decodeObject(t, got.stdout); result["valid"] != false {
		t.Errorf("stdout = %q", got.stdout)
	}
	if !strings.Contains(got.stderr, "PATH_INVALID Props/Shield.usda: Bad.") || !strings.Contains(got.stderr, "files_rejected") {
		t.Errorf("stderr = %q", got.stderr)
	}
}

func TestSceneUploadUSDCheckOnAGLTFSceneListsItsFiles(t *testing.T) {
	fake := startFake(t)
	got := runCommand(t, "scene", "upload", "--scene-dir", sceneDir(t, "scene-glb"), "--scene-name", "Checked", "--check", "--format", "json")
	if got.code != 0 {
		t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
	}
	body := string(fake.Requests()[1].Body)
	if !strings.Contains(body, `"path":"scene.glb"`) || !strings.Contains(body, `"kind":"scene"`) {
		t.Errorf("validate body = %s", body)
	}
	if result := decodeObject(t, got.stdout); result["valid"] != true || result["format"] != "glb" {
		t.Errorf("result = %v", result)
	}
}

func TestUSDFlagsAreValidated(t *testing.T) {
	startFake(t)
	dir := usdDir(t, "scene-usd")
	got := runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "X", "--check", "--dry-run")
	if got.code != 4 || !strings.Contains(got.stderr, "--check and --dry-run cannot be combined") {
		t.Errorf("both: exit %d stderr %q", got.code, got.stderr)
	}
	got = runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "X", "--parallel", "0")
	if got.code != 4 || !strings.Contains(got.stderr, "invalid --parallel 0") {
		t.Errorf("parallel: exit %d stderr %q", got.code, got.stderr)
	}
	if got := runCommand(t, "ego", "upload", "--slot", "head", "--ego-dir", dir, "--scene-id", "s", "--parallel", "2"); got.code == 0 || !strings.Contains(got.stderr, "unknown flag: --parallel") {
		t.Errorf("ego --parallel: exit %d stderr %q", got.code, got.stderr)
	}
}

func TestSceneUploadUSDLocalCheckFailureListsEveryFinding(t *testing.T) {
	fake := startFake(t)
	dir := usdDir(t, "scene-usd")
	if err := os.WriteFile(filepath.Join(dir, "Second.usda"), []byte("#usda 1.0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Props", "empty.png"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got := runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "Bad")
	if got.code != 4 || got.stdout != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", got.code, got.stdout, got.stderr)
	}
	for _, want := range []string{"FILE_EMPTY Props/empty.png", "MULTIPLE_MODELS", "found 2 errors"} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("stderr lacks %q: %q", want, got.stderr)
		}
	}
	if n := len(fake.Requests()); n != 0 {
		t.Errorf("fake received %d requests", n)
	}
}

func TestSceneUploadUSDGatewayRejectionIsExitFourWithFindings(t *testing.T) {
	fake := startFake(t)
	fake.FailRoute("POST /v0/uploads", http.StatusBadRequest, `{"code":"INVALID_FILES","message":"The file list is invalid.","errors":[{"code":"PATH_TOO_LONG","path":"Props/Shield.usda","message":"Too long."}]}`, http.Header{"Content-Type": {"application/json"}})
	dir := usdDir(t, "scene-usd")
	got := runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "Rejected", "--format", "json")
	if got.code != 4 || got.stdout != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", got.code, got.stdout, got.stderr)
	}
	var record map[string]any
	last := strings.Split(strings.TrimRight(got.stderr, "\n"), "\n")
	if err := json.Unmarshal([]byte(last[len(last)-1]), &record); err != nil {
		t.Fatalf("stderr: %v: %q", err, got.stderr)
	}
	errs, _ := record["errors"].([]any)
	if record["error"] != "files_rejected" || record["code"] != "INVALID_FILES" || record["message"] != "The file list is invalid." || len(errs) != 1 {
		t.Errorf("record = %v", record)
	}
	assertNoSettingsFile(t, dir)
}

func TestSceneUploadUSDBatchFailureNamesTheUpload(t *testing.T) {
	fake := startFake(t)
	fake.SetBatchedThresholds(2, 1<<30, 500<<20)
	dir := usdDir(t, "scene-usd")
	addUSDLayers(t, dir, "Props", 2)
	fake.FailRoute("PUT /v0/uploads/{sceneId}/{uploadId}/files", http.StatusBadRequest, `{"code":"FILE_INVALID","message":"Root.usda is not OpenUSD."}`, http.Header{"Content-Type": {"application/json"}})
	got := runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "Bad", "--format", "json")
	if got.code != 4 {
		t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
	}
	uploads := fake.BatchedUploads()
	result := decodeObject(t, got.stdout)
	if len(uploads) != 1 || result["uploadId"] != uploads[0].UploadID || result["flow"] != "batched" {
		t.Errorf("result = %v, uploads %+v", result, uploads)
	}
	if !strings.Contains(got.stderr, "Batch 1 of upload "+uploads[0].UploadID+" failed") || !strings.Contains(got.stderr, "Root.usda is not OpenUSD.") {
		t.Errorf("stderr = %q", got.stderr)
	}
	lines := strings.Split(strings.TrimRight(got.stderr, "\n"), "\n")
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &record); err != nil || record["error"] != "files_rejected" || record["code"] != "FILE_INVALID" {
		t.Errorf("record = %v (%v)", record, err)
	}
	assertNoSettingsFile(t, dir)
}

func TestSceneUploadUSDBatchFailureWithoutAJSONBodyKeepsItsText(t *testing.T) {
	fake := startFake(t)
	fake.SetBatchedThresholds(2, 1<<30, 500<<20)
	dir := usdDir(t, "scene-usd")
	addUSDLayers(t, dir, "Props", 2)
	fake.FailRoute("PUT /v0/uploads/{sceneId}/{uploadId}/files", http.StatusRequestEntityTooLarge, "", nil)
	got := runCommand(t, "scene", "upload", "--scene-dir", dir, "--scene-name", "Big")
	if got.code != 4 || !strings.Contains(got.stderr, "Batch 1 of upload ") || !strings.Contains(got.stderr, "size limit") {
		t.Errorf("exit %d, stderr %q", got.code, got.stderr)
	}
}

func TestSceneUploadUSDCheckOnAnUnknownSceneExitsThree(t *testing.T) {
	startFake(t)
	got := runCommand(t, "scene", "upload", "--scene-dir", usdDir(t, "scene-usd"), "--scene-id", "no-such-scene", "--check")
	if got.code != 3 || !strings.Contains(got.stderr, "not found in the project") {
		t.Errorf("exit %d, stderr %q", got.code, got.stderr)
	}
}

func TestSceneUploadCheckOnAGLTFSceneNeedsASceneName(t *testing.T) {
	fake := startFake(t)
	got := runCommand(t, "scene", "upload", "--scene-dir", sceneDir(t, "scene-glb"), "--check")
	if got.code != 4 || len(fake.Requests()) != 0 {
		t.Errorf("exit %d, %d requests, stderr %q", got.code, len(fake.Requests()), got.stderr)
	}
}

func TestObjectUploadUSDSingleFlowSavesTheManifest(t *testing.T) {
	fake := startFake(t)
	objectScene(fake)
	dir := usdDir(t, "object-usd")
	got := runCommand(t, "object", "upload", "--object-dir", dir, "--object-filename", "shield", "--scene-id", objectSceneID, "--format", "json")
	if got.code != 0 {
		t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
	}
	result := decodeObject(t, got.stdout)
	if result["flow"] != "single" || result["format"] != "usd" || result["fileCount"] != float64(2) || result["versionNumber"] != float64(2) || result["manifestUploaded"] != true {
		t.Errorf("result = %v", result)
	}
	var upload fakegateway.Recorded
	for _, r := range fake.Requests() {
		if r.Path == "/v0/objects/"+objectSceneID+"/shield" {
			upload = r
		}
	}
	if upload.Method != http.MethodPost || upload.Query.Get("version") != "2" || len(upload.Parts) != 4 || upload.Parts[0].Filename != "Textures/shield.png" || upload.Parts[2].Filename != "cvr_object_thumbnail.png" {
		t.Errorf("upload = %+v", upload)
	}
	m := loadManifest(t, objectManifestPath())
	if len(m.Objects) != 1 || m.Objects[0].Mesh != "shield" {
		t.Errorf("manifest = %+v", m.Objects)
	}
}

func TestObjectUploadUSDBatchedFlowWarnsAboutTheThumbnail(t *testing.T) {
	fake := startFake(t)
	objectScene(fake)
	fake.SetBatchedThresholds(2, 1<<30, 500<<20)
	dir := usdDir(t, "object-usd")
	addUSDLayers(t, dir, "Textures", 2)
	got := runCommand(t, "object", "upload", "--object-dir", dir, "--object-filename", "shield", "--scene-id", objectSceneID, "--version", "1", "--format", "json")
	if got.code != 0 {
		t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
	}
	result := decodeObject(t, got.stdout)
	uploads := fake.BatchedUploads()
	if len(uploads) != 1 || !uploads[0].Completed || uploads[0].Kind != "object" || uploads[0].Version != 1 {
		t.Fatalf("uploads = %+v", uploads)
	}
	if result["flow"] != "batched" || result["uploadId"] != uploads[0].UploadID || result["thumbnailSkipped"] != true || result["fileCount"] != float64(4) {
		t.Errorf("result = %v", result)
	}
	if !strings.Contains(got.stderr, "carries no cvr_object_thumbnail.png") {
		t.Errorf("stderr = %q", got.stderr)
	}
}

func TestObjectUploadUSDDryRunAndCheck(t *testing.T) {
	fake := startFake(t)
	objectScene(fake)
	t.Setenv("C3D_DEVELOPER_API_KEY", "")
	dir := usdDir(t, "object-usd")
	got := runCommand(t, "object", "upload", "--object-dir", dir, "--object-filename", "shield", "--scene-id", objectSceneID, "--dry-run")
	if got.code != 0 || len(fake.Requests()) != 0 {
		t.Fatalf("dry run: exit %d, stderr %q, %d requests", got.code, got.stderr, len(fake.Requests()))
	}
	if !strings.Contains(got.stdout, "POST /uploads\n") || !strings.Contains(got.stdout, "Single: POST /objects/"+objectSceneID+"/shield?version=<resolved at run time> with the parts above") {
		t.Errorf("stdout = %q", got.stdout)
	}
	t.Setenv("C3D_DEVELOPER_API_KEY", fake.Key())
	got = runCommand(t, "object", "upload", "--object-dir", dir, "--object-filename", "shield", "--scene-id", objectSceneID, "--check", "--format", "json")
	if got.code != 0 {
		t.Fatalf("check: exit %d, stderr %q", got.code, got.stderr)
	}
	if result := decodeObject(t, got.stdout); result["valid"] != true || result["rootFile"] != "shield.usda" {
		t.Errorf("result = %v", result)
	}
	body := string(fake.Requests()[1].Body)
	if !strings.Contains(body, `"kind":"object"`) || !strings.Contains(body, `"objectId":"shield"`) || strings.Contains(body, `"version"`) {
		t.Errorf("validate body = %s", body)
	}
}

func TestEgoUploadUSDPostsOnceAndNamesTheModelAfterTheSlot(t *testing.T) {
	fake := startFake(t)
	egoScene(fake)
	dir := usdDir(t, "ego-usd")
	got := runCommand(t, "ego", "upload", "--slot", "head", "--ego-dir", dir, "--scene-id", egoSceneID, "--format", "json")
	if got.code != 0 {
		t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
	}
	result := decodeOne(t, got.stdout)
	if result["slot"] != "head" || result["model"] != "head.usda" || result["fileCount"] != float64(3) || result["flow"] != "single" || result["format"] != "usd" || result["versionNumber"] != float64(2) {
		t.Errorf("result = %v", result)
	}
	sent := postsTo(fake)
	if len(sent) != 2 || sent[1].Path != "/v0/scenes/"+egoSceneID+"/egos/head" || sent[1].Query.Get("version") != "2" || len(sent[1].Parts) != 4 {
		t.Errorf("POSTs = %+v", sent)
	}
	got = runCommand(t, "ego", "upload", "--slot", "head", "--ego-dir", dir, "--scene-id", egoSceneID, "--check")
	if got.code != 0 || !strings.HasPrefix(got.stdout, "Valid: true\nFlow: single\nFormat: usd\nRoot: head.usda\n") {
		t.Errorf("check: exit %d stdout %q stderr %q", got.code, got.stdout, got.stderr)
	}
	got = runCommand(t, "ego", "upload", "--slot", "head", "--ego-dir", dir, "--scene-id", egoSceneID, "--dry-run")
	if got.code != 0 || !strings.Contains(got.stdout, "Single: POST /scenes/"+egoSceneID+"/egos/head?version=<resolved at run time>") {
		t.Errorf("dry run: exit %d stdout %q", got.code, got.stdout)
	}
}

func TestGLTFUploadsStillWorkBesideUSD(t *testing.T) {
	fake := startFake(t)
	got := runCommand(t, "scene", "upload", "--scene-dir", sceneDir(t, "scene-gltf"), "--scene-name", "Still glTF")
	if got.code != 0 {
		t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
	}
	for _, line := range requestLines(fake) {
		if strings.Contains(line, "/uploads") {
			t.Errorf("a glTF upload called %s", line)
		}
	}
}

func TestSceneUploadUSDRepeatedAfterCompletionExitsOne(t *testing.T) {
	fake := startFake(t)
	fake.SetBatchedThresholds(2, 1<<30, 500<<20)
	dir := usdDir(t, "scene-usd")
	addUSDLayers(t, dir, "Props", 2)
	args := []string{"scene", "upload", "--scene-dir", dir, "--scene-name", "Big", "--format", "json"}
	if got := runCommand(t, args...); got.code != 0 {
		t.Fatalf("first: exit %d, stderr %q", got.code, got.stderr)
	}
	got := runCommand(t, args...)
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, `"error":"upload_already_completed"`) || !strings.Contains(got.stderr, "nothing was sent") {
		t.Errorf("repeat: exit %d, stdout %q, stderr %q", got.code, got.stdout, got.stderr)
	}
}
