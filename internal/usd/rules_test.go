package usd

import (
	"fmt"
	"strings"
	"testing"
)

func entries(paths ...string) []FileEntry {
	out := make([]FileEntry, len(paths))
	for i, p := range paths {
		out[i] = FileEntry{Path: p, Size: 1}
	}
	return out
}

func codesOf(f *Findings) []string {
	var out []string
	for _, finding := range f.List {
		out = append(out, string(finding.Code)+"|"+finding.Path)
	}
	return out
}

func TestPathErrorRefusesWhatTheGatewayRefuses(t *testing.T) {
	bad := map[string]string{
		"":                        "empty path",
		`Props\Shield.usda`:       `may not contain '\'`,
		"../Root.usda":            "may not contain '..'",
		"Props/../Root.usda":      "may not contain '..'",
		"/Root.usda":              "empty folder or file name",
		"Props/":                  "empty folder or file name",
		"Props//Shield.usda":      "empty folder or file name",
		"Props/Shi\x01eld.usda":   "control character",
		"Props/Shi\x7feld.usda":   "control character",
		"a~b.usda":                `may not contain '~'`,
		"a<b.usda":                `may not contain '<'`,
		"a>b.usda":                `may not contain '>'`,
		`a"b.usda`:                `may not contain '"'`,
		"a?b.usda":                `may not contain '?'`,
		"a#b.usda":                `may not contain '#'`,
		"a%b.usda":                `may not contain '%'`,
		"Props/盾.usda":            "outside Latin-1",
		"./Root.usda":             "starts or ends with a dot or a space",
		".Props/Shield.usda":      "starts or ends with a dot or a space",
		"Props./Shield.usda":      "starts or ends with a dot or a space",
		" Props/Shield.usda":      "starts or ends with a dot or a space",
		"Props/Shield.usda ":      "starts or ends with a dot or a space",
		"Props\u00a0/Shield.usda": "starts or ends with a dot or a space",
		strings.Repeat("a", 253):  "too long",
	}
	for path, want := range bad {
		err := PathError(path)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("PathError(%q) = %v, want %q", path, err, want)
		}
	}
	good := []string{"Root.usda", "Props/Shield.usd", "Materials/Textures/base.png", "a b/c d.usda", "Ünïcode.usda", strings.Repeat("a", 252), "x.usda.gz"}
	for _, path := range good {
		if err := PathError(path); err != nil {
			t.Errorf("PathError(%q) = %v, want nil", path, err)
		}
	}
	if err := PathError(strings.Repeat("a", 252) + ".gz"); err != nil {
		t.Errorf("a .gz suffix does not count toward the length: %v", err)
	}
}

func TestCheckPathsReservedNamesAndCollisions(t *testing.T) {
	var f Findings
	CheckPaths([]string{"conversion.json", "Props/conversion.log", "Root.usda", "root.USDA", "a.png", "a.png.gz", "Props/x.usda", "Props/x.usda"}, &f)
	want := []string{
		"NAME_RESERVED|conversion.json",
		"DUPLICATE_FILE|root.USDA",
		"DUPLICATE_FILE|a.png.gz",
		"DUPLICATE_FILE|Props/x.usda",
	}
	if got := codesOf(&f); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("findings = %v, want %v", got, want)
	}
	if !strings.Contains(f.List[3].Message, "duplicate file") {
		t.Errorf("same path twice says duplicate: %q", f.List[3].Message)
	}
	if !strings.Contains(f.List[1].Message, "same name") {
		t.Errorf("case collision says same name: %q", f.List[1].Message)
	}
}

func TestCheckPathsTooManyFilesIsTheOnlyFinding(t *testing.T) {
	paths := make([]string, MaxFiles+1)
	for i := range paths {
		paths[i] = fmt.Sprintf("Props/%d.usda", i)
	}
	paths[0] = "bad~.usda"
	var f Findings
	CheckPaths(paths, &f)
	if len(f.List) != 1 || f.List[0].Code != TooManyFiles {
		t.Errorf("findings = %v, want one TOO_MANY_FILES", codesOf(&f))
	}
}

func TestCheckSetRules(t *testing.T) {
	cases := []struct {
		name  string
		kind  Kind
		files []FileEntry
		want  []string
	}{
		{"no files", Scene, nil, []string{"NO_FILES|"}},
		{"valid scene", Scene, entries("Root.usda", "Props/Shield.usda", "Materials/base.png"), nil},
		{"root in a subfolder only", Scene, entries("Props/Shield.usda", "base.png"), []string{"MODEL_MISSING|"}},
		{"two roots", Scene, entries("A.usda", "B.usdz"), []string{"MULTIPLE_MODELS|"}},
		{"glb beside the root", Scene, entries("Root.usda", "scene.glb"), []string{"MULTIPLE_MODELS|scene.glb"}},
		{"nested glb is a file", Scene, entries("Root.usda", "Props/old.glb"), nil},
		{"pre-compressed usd", Scene, entries("Root.usda.gz"), []string{"FILE_PRE_COMPRESSED|Root.usda.gz", "MODEL_MISSING|"}},
		{"pre-compressed texture", Scene, entries("Root.usda", "Materials/base.png.gz"), []string{"FILE_PRE_COMPRESSED|Materials/base.png.gz"}},
		{"ego keeps a gz texture", Ego, entries("head.usda", "Textures/skin.png.gz"), nil},
		{"empty file", Scene, []FileEntry{{Path: "Root.usda", Size: 10}, {Path: "Materials/base.png", Size: 0}}, []string{"FILE_EMPTY|Materials/base.png"}},
		{"server-owned names", Scene, entries("Root.usda", "settings.json", "ego.json", "cvr_object_thumbnail.png"), []string{"NAME_RESERVED|settings.json", "NAME_RESERVED|ego.json", "NAME_RESERVED|cvr_object_thumbnail.png"}},
		{"ego keeps ego.json", Ego, entries("head.usda", "ego.json"), nil},
		{"ego refuses settings.json", Ego, entries("head.usda", "settings.json"), []string{"NAME_RESERVED|settings.json"}},
		{"nested server-owned names are files", Object, entries("shield.usda", "Props/settings.json"), nil},
		{"bad path and missing root", Scene, entries("Props/a~b.usda"), []string{"PATH_INVALID|Props/a~b.usda", "MODEL_MISSING|"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var f Findings
			CheckSet(c.kind, c.files, &f)
			if got := codesOf(&f); strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Errorf("findings = %v, want %v", got, c.want)
			}
		})
	}
}

func TestFindingsDedupAndCap(t *testing.T) {
	var f Findings
	f.Add(PathInvalid, "a", "first")
	f.Add(PathInvalid, "a", "second")
	f.Add(DuplicateFile, "a", "other code")
	if len(f.List) != 2 {
		t.Fatalf("list = %v, want the same path once per code", f.List)
	}
	for i := 0; i < MaxFindings+5; i++ {
		f.Add(ModelMissing, "", "no path, never deduplicated")
	}
	if len(f.List) != MaxFindings || !f.Truncated {
		t.Errorf("len %d truncated %t, want %d and true", len(f.List), f.Truncated, MaxFindings)
	}
	lines := f.Messages()
	if lines[0] != "PATH_INVALID a: first" || lines[1] != "DUPLICATE_FILE a: other code" || lines[2] != "MODEL_MISSING: no path, never deduplicated" {
		t.Errorf("lines = %q", lines[:3])
	}
	if last := lines[len(lines)-1]; !strings.HasPrefix(last, "and more") {
		t.Errorf("last line = %q, want the truncation note", last)
	}
}

func TestCheckErrorCountsFindings(t *testing.T) {
	one := &CheckError{Findings: Findings{List: []Finding{{Code: ModelMissing}}}}
	if got := one.Error(); !strings.Contains(got, "found 1 error;") {
		t.Errorf("one = %q", got)
	}
	two := &CheckError{Findings: Findings{List: []Finding{{Code: ModelMissing}, {Code: FileEmpty, Path: "a"}}}}
	if got := two.Error(); !strings.Contains(got, "found 2 errors;") {
		t.Errorf("two = %q", got)
	}
	trunc := &CheckError{Findings: Findings{List: make([]Finding, MaxFindings), Truncated: true}}
	if got := trunc.Error(); !strings.Contains(got, "found 100 or more errors") {
		t.Errorf("truncated = %q", got)
	}
}
