package usd

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/gateway"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// copyFixture copies testdata/<name> and its subdirectories into a fresh
// temporary directory.
func copyFixture(t *testing.T, name string) string {
	t.Helper()
	src := filepath.Join("..", "..", "testdata", name)
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func writeFile(t *testing.T, dir, name string, content []byte) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func sceneOptions() Options {
	return Options{Kind: Scene, Exclude: []string{"screenshot.png", "settings.json"}, ExcludeDirs: []string{"screenshot"}}
}

func checkErrorOf(t *testing.T, err error) *CheckError {
	t.Helper()
	var check *CheckError
	if !errors.As(err, &check) {
		t.Fatalf("err = %v, want *CheckError", err)
	}
	return check
}

func TestPlanDirListsTheTreeWithoutTheScreenshot(t *testing.T) {
	dir := copyFixture(t, "scene-usd")
	plan, err := PlanDir(dir, sceneOptions())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Materials/Textures/base.png", "Props/Shield.usda", "Root.usda"}
	if got := Paths(plan.Files); !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if plan.Root.Path != "Root.usda" || plan.Format != "usda" || plan.Kind != Scene {
		t.Errorf("root %q format %q kind %v", plan.Root.Path, plan.Format, plan.Kind)
	}
	var total int64
	for _, f := range plan.Files {
		info, err := os.Stat(f.AbsPath)
		if err != nil {
			t.Fatal(err)
		}
		total += info.Size()
		if f.Size != info.Size() {
			t.Errorf("%s size %d, want %d", f.Path, f.Size, info.Size())
		}
	}
	if plan.TotalBytes != total || len(plan.Warnings) != 0 || len(plan.Skipped) != 0 {
		t.Errorf("total %d (want %d) warnings %v skipped %v", plan.TotalBytes, total, plan.Warnings, plan.Skipped)
	}
}

func TestPlanDirAcceptsUSDZAndCrate(t *testing.T) {
	for _, c := range []struct{ fixture, root, format string }{{"scene-usdz", "Scene.usdz", "usdz"}, {"scene-usdc", "Root.usdc", "usdc"}} {
		plan, err := PlanDir(copyFixture(t, c.fixture), sceneOptions())
		if err != nil {
			t.Fatalf("%s: %v", c.fixture, err)
		}
		if plan.Root.Path != c.root || plan.Format != c.format || len(plan.Files) != 1 {
			t.Errorf("%s: root %q format %q files %v", c.fixture, plan.Root.Path, plan.Format, Paths(plan.Files))
		}
	}
}

func TestPlanDirWarnsAboutFilesBesideAUSDZ(t *testing.T) {
	dir := copyFixture(t, "scene-usdz")
	writeFile(t, dir, "Textures/extra.png", []byte("x"))
	plan, err := PlanDir(dir, sceneOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "self-contained") {
		t.Errorf("warnings = %v", plan.Warnings)
	}
}

func TestPlanDirSkipsHiddenAndSystemFilesAtEveryDepth(t *testing.T) {
	dir := copyFixture(t, "scene-usd")
	writeFile(t, dir, ".DS_Store", []byte("x"))
	writeFile(t, dir, "Props/Thumbs.db", []byte("x"))
	writeFile(t, dir, "Props/desktop.ini", []byte("x"))
	writeFile(t, dir, ".git/HEAD", []byte("x"))
	writeFile(t, dir, "Props/.hidden/layer.usda", []byte("#usda 1.0"))
	plan, err := PlanDir(dir, sceneOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 3 || len(plan.Warnings) != 0 {
		t.Errorf("files = %v warnings %v", Paths(plan.Files), plan.Warnings)
	}
}

func TestPlanDirSkipsSymlinksWithAWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	dir := copyFixture(t, "scene-usd")
	if err := os.Symlink(filepath.Join(dir, "Root.usda"), filepath.Join(dir, "Props", "link.usda")); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(filepath.Join(dir, "Materials"), filepath.Join(dir, "Linked")); err != nil {
		t.Skip(err)
	}
	plan, err := PlanDir(dir, sceneOptions())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Linked", "Props/link.usda"}; !slices.Equal(plan.Skipped, want) {
		t.Errorf("skipped = %v, want %v", plan.Skipped, want)
	}
	if len(plan.Files) != 3 || len(plan.Warnings) != 2 {
		t.Errorf("files %v warnings %v", Paths(plan.Files), plan.Warnings)
	}
}

func TestPlanDirReportsEveryRuleFailureAtOnce(t *testing.T) {
	dir := copyFixture(t, "scene-usd")
	writeFile(t, dir, "Second.usdc", []byte("PXR-USDC"))
	writeFile(t, dir, "Props/empty.png", nil)
	writeFile(t, dir, "Props/a#b.png", []byte("x"))
	writeFile(t, dir, "settings.json", []byte("{}"))
	opts := sceneOptions()
	opts.Exclude = []string{"screenshot.png"}
	check := checkErrorOf(t, func() error { _, err := PlanDir(dir, opts); return err }())
	want := []string{"PATH_INVALID|Props/a#b.png", "FILE_EMPTY|Props/empty.png", "NAME_RESERVED|settings.json", "MULTIPLE_MODELS|"}
	if got := codesOf(&check.Findings); !slices.Equal(got, want) {
		t.Errorf("findings = %v, want %v", got, want)
	}
}

func TestPlanDirRunsContentChecksOnlyWhenTheListIsValid(t *testing.T) {
	dir := copyFixture(t, "scene-usd")
	if err := os.WriteFile(filepath.Join(dir, "Props", "Shield.usda"), []byte("PXR-USDC crate in a .usda"), 0o644); err != nil {
		t.Fatal(err)
	}
	check := checkErrorOf(t, func() error { _, err := PlanDir(dir, sceneOptions()); return err }())
	if got := codesOf(&check.Findings); !slices.Equal(got, []string{"FILE_INVALID|Props/Shield.usda"}) {
		t.Errorf("findings = %v", got)
	}
	if !strings.Contains(check.Findings.List[0].Message, "rename it with a .usdc extension") {
		t.Errorf("message = %q", check.Findings.List[0].Message)
	}
}

func TestPlanDirEmptyDirectoryIsNoFiles(t *testing.T) {
	check := checkErrorOf(t, func() error { _, err := PlanDir(t.TempDir(), sceneOptions()); return err }())
	if got := codesOf(&check.Findings); !slices.Equal(got, []string{"NO_FILES|"}) {
		t.Errorf("findings = %v", got)
	}
}

func TestPlanDirObjectExcludesTheThumbnailAndEgoKeepsItsManifest(t *testing.T) {
	object, err := PlanDir(copyFixture(t, "object-usd"), Options{Kind: Object, Exclude: []string{"cvr_object_thumbnail.png"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := Paths(object.Files); !slices.Equal(got, []string{"Textures/shield.png", "shield.usda"}) {
		t.Errorf("object files = %v", got)
	}
	ego, err := PlanDir(copyFixture(t, "ego-usd"), Options{Kind: Ego})
	if err != nil {
		t.Fatal(err)
	}
	if got := Paths(ego.Files); !slices.Equal(got, []string{"Textures/skin.png", "ego.json", "head.usda"}) {
		t.Errorf("ego files = %v", got)
	}
}

func TestPartsUsePathsAsFilenamesAndOpenInsideTheDirectory(t *testing.T) {
	plan, err := PlanDir(copyFixture(t, "scene-usd"), sceneOptions())
	if err != nil {
		t.Fatal(err)
	}
	parts := plan.Parts("file")
	if len(parts) != 3 || parts[0].Field != "file" || parts[0].Filename != "Materials/Textures/base.png" || parts[0].Size != plan.Files[0].Size {
		t.Fatalf("parts = %+v", parts)
	}
	rc, err := parts[2].Open()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(rc); err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
	if !bytes.HasPrefix(buf.Bytes(), []byte("#usda")) {
		t.Errorf("Root.usda content = %q", buf.String())
	}
}

func TestContainsUSDFindsNestedFilesOnly(t *testing.T) {
	dir := t.TempDir()
	if found, _ := ContainsUSD(dir); found {
		t.Error("empty directory reports USD")
	}
	writeFile(t, dir, "scene.glb", []byte("x"))
	writeFile(t, dir, ".hidden/a.usda", []byte("x"))
	if found, _ := ContainsUSD(dir); found {
		t.Error("a hidden .usda counts")
	}
	writeFile(t, dir, "Props/Layer.USD", []byte("x"))
	if found, err := ContainsUSD(dir); !found || err != nil {
		t.Errorf("found %t err %v", found, err)
	}
}

func TestCheckContentMagicBytes(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"a.usda", "#usda 1.0\n", ""},
		{"b.usdc", "PXR-USDC\x00\x00", ""},
		{"c.usd", "#usda 1.0\n", ""},
		{"d.usd", "PXR-USDC", ""},
		{"e.usda", "PXR-USDC", "rename it with a .usdc"},
		{"f.usdc", "#usda 1.0", "rename it with a .usda"},
		{"g.usd", "hello", "not a recognizable USD file"},
		{"h.usda", "", "not a recognizable USD file"},
		{"i.png", "not checked", ""},
	}
	for _, c := range cases {
		writeFile(t, dir, c.name, []byte(c.content))
		finding, err := CheckContent(c.name, filepath.Join(dir, c.name))
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case c.want == "" && finding != nil:
			t.Errorf("%s: unexpected finding %v", c.name, finding)
		case c.want != "" && (finding == nil || finding.Code != FileInvalid || finding.Path != c.name || !strings.Contains(finding.Message, c.want)):
			t.Errorf("%s: finding = %v, want %q", c.name, finding, c.want)
		}
	}
}

func zipBytes(t *testing.T, method uint16, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, name := range names {
		f, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(strings.Repeat(name, 20))); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCheckContentUSDZ(t *testing.T) {
	dir := t.TempDir()
	stored := zipBytes(t, zip.Store, "Root.usda", "base.png")
	deflated := zipBytes(t, zip.Deflate, "Root.usda", "base.png")
	withComment := append(slices.Clone(stored), 0)
	withComment[len(withComment)-3] = 1 // comment length 1, then the one comment byte
	cases := []struct {
		name    string
		content []byte
		want    string
	}{
		{"ok.usdz", stored, ""},
		{"deflated.usdz", deflated, "compressed entries (Root.usda, base.png)"},
		{"truncated.usdz", stored[:len(stored)-30], "truncated or corrupt"},
		{"notzip.usdz", []byte("#usda 1.0"), "missing zip signature"},
		{"empty.usdz", nil, "missing zip signature"},
		{"comment.usdz", withComment, ""},
	}
	for _, c := range cases {
		writeFile(t, dir, c.name, c.content)
		finding, err := CheckContent(c.name, filepath.Join(dir, c.name))
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case c.want == "" && finding != nil:
			t.Errorf("%s: unexpected finding %v", c.name, finding)
		case c.want != "" && (finding == nil || !strings.Contains(finding.Message, c.want)):
			t.Errorf("%s: finding = %v, want %q", c.name, finding, c.want)
		}
	}
}

func TestCheckContentUSDZDeclaringMoreThanItHolds(t *testing.T) {
	dir := t.TempDir()
	data := zipBytes(t, zip.Store, "Root.usda")
	// The compressed size of the only entry sits 20 bytes into the central
	// directory header; the end record names where that header starts.
	end := bytes.LastIndex(data, []byte{0x50, 0x4b, 0x05, 0x06})
	cdOffset := int(data[end+16]) | int(data[end+17])<<8 | int(data[end+18])<<16 | int(data[end+19])<<24
	copy(data[cdOffset+20:], []byte{0xff, 0xff, 0xff, 0x0f})
	writeFile(t, dir, "big.usdz", data)
	finding, err := CheckContent("big.usdz", filepath.Join(dir, "big.usdz"))
	if err != nil {
		t.Fatal(err)
	}
	if finding == nil || !strings.Contains(finding.Message, "truncated or corrupt") {
		t.Errorf("finding = %v", finding)
	}
}

func TestBatchesRespectBothLimits(t *testing.T) {
	var files []LocalFile
	for i := 1; i <= 7; i++ {
		files = append(files, LocalFile{FileEntry: FileEntry{Path: fmt.Sprintf("f%d", i), Size: int64(i * 10)}})
	}
	files = append(files, LocalFile{FileEntry: FileEntry{Path: "huge", Size: 1000}}, LocalFile{FileEntry: FileEntry{Path: "last", Size: 5}})
	batches := Batches(files, 3, 100)
	var got []string
	for _, b := range batches {
		var names []string
		var size int64
		for _, f := range b {
			names = append(names, f.Path)
			size += f.Size
		}
		if len(b) > 3 || (size > 100 && len(b) > 1) {
			t.Errorf("batch %v breaks a limit (%d files, %d bytes)", names, len(b), size)
		}
		got = append(got, strings.Join(names, "+"))
	}
	want := []string{"f1+f2+f3", "f4+f5", "f6", "f7", "huge", "last"}
	if !slices.Equal(got, want) {
		t.Errorf("batches = %v, want %v", got, want)
	}
	if n := len(Batches(files, 0, 0)); n != 1 {
		t.Errorf("no limits: %d batches, want 1", n)
	}
	if n := len(Batches(nil, 3, 100)); n != 0 {
		t.Errorf("no files: %d batches, want 0", n)
	}
}

func TestManifestJSONIsStable(t *testing.T) {
	got := string(ManifestJSON([]FileEntry{{Path: "Root.usda", Size: 10}, {Path: "Props/a.usda", Size: 2}}))
	if want := `{"files":[{"path":"Root.usda","size":10},{"path":"Props/a.usda","size":2}]}`; got != want {
		t.Errorf("manifest = %s, want %s", got, want)
	}
	if got := string(ManifestJSON(nil)); got != `{"files":[]}` {
		t.Errorf("empty manifest = %s", got)
	}
	part := ManifestPart(nil)
	if part.Field != ManifestField || part.Filename != "" || part.ContentType != "application/json" || part.Size != int64(len(`{"files":[]}`)) {
		t.Errorf("part = %+v", part)
	}
}

func TestIdempotencyKeyFollowsTheFilesNotTheirOrder(t *testing.T) {
	now := time.Now()
	a := LocalFile{FileEntry: FileEntry{Path: "Root.usda", Size: 10}, ModTime: now}
	b := LocalFile{FileEntry: FileEntry{Path: "Props/x.usda", Size: 20}, ModTime: now}
	req := gateway.StartRequest{Target: gateway.Target{Kind: "scene"}, SceneName: "S"}
	key := IdempotencyKey(req, []LocalFile{a, b})
	if !strings.HasPrefix(key, "cli-") || len(key) != 4+32 {
		t.Fatalf("key = %q", key)
	}
	if IdempotencyKey(req, []LocalFile{b, a}) != key {
		t.Error("order changed the key")
	}
	touched := a
	touched.ModTime = now.Add(time.Second)
	if IdempotencyKey(req, []LocalFile{touched, b}) == key {
		t.Error("a changed modification time kept the key")
	}
	grown := a
	grown.Size++
	if IdempotencyKey(req, []LocalFile{grown, b}) == key {
		t.Error("a changed size kept the key")
	}
	other := req
	other.SceneName = "T"
	if IdempotencyKey(other, []LocalFile{a, b}) == key {
		t.Error("another scene name kept the key")
	}
	other = req
	other.Target.SceneID = "s"
	if IdempotencyKey(other, []LocalFile{a, b}) == key {
		t.Error("another target kept the key")
	}
	// the gateway's fingerprint covers these too, and a repeated key with
	// another fingerprint is refused
	other = req
	other.Scale = 2
	if IdempotencyKey(other, []LocalFile{a, b}) == key {
		t.Error("another scale kept the key")
	}
	other = req
	other.SDKVersion = "cli-go-v9.9.9"
	if IdempotencyKey(other, []LocalFile{a, b}) == key {
		t.Error("another sdkVersion kept the key")
	}
}
