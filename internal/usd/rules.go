package usd

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/model"
)

// Code is the gateway's stable name for one kind of problem with an upload's
// file list.
type Code string

const (
	NoFiles            Code = "NO_FILES"
	TooManyFiles       Code = "TOO_MANY_FILES"
	TargetInvalid      Code = "TARGET_INVALID"
	PathInvalid        Code = "PATH_INVALID"
	NameReserved       Code = "NAME_RESERVED"
	DuplicateFile      Code = "DUPLICATE_FILE"
	FileEmpty          Code = "FILE_EMPTY"
	FileTooLarge       Code = "FILE_TOO_LARGE"
	FilePreCompressed  Code = "FILE_PRE_COMPRESSED"
	FileTypeNotAllowed Code = "FILE_TYPE_NOT_ALLOWED"
	FileInvalid        Code = "FILE_INVALID"
	ModelMissing       Code = "MODEL_MISSING"
	MultipleModels     Code = "MULTIPLE_MODELS"
	UploadTooLarge     Code = "UPLOAD_TOO_LARGE"
)

// Kind is what the files are uploaded as.
type Kind int

const (
	Scene Kind = iota + 1
	Object
	Ego
)

func (k Kind) String() string {
	switch k {
	case Scene:
		return "scene"
	case Object:
		return "object"
	case Ego:
		return "ego"
	}
	return fmt.Sprintf("Kind(%d)", int(k))
}

const (
	// MaxFiles is the most files one OpenUSD upload may hold.
	MaxFiles = 20_000
	// MaxPathLength is the longest path the gateway stores: its name column
	// holds the path plus ".gz" in 255 bytes.
	MaxPathLength = 252
	// MaxFindings is the most findings kept; Findings.Truncated says there
	// were more.
	MaxFindings = 100

	unstorableCharacters = "~<>\"?#%"
)

var (
	reservedNames    = map[string]bool{"conversion.json": true, "conversion.log": true}
	serverOwnedNames = map[string]bool{"settings.json": true, "ego.json": true, "cvr_object_thumbnail.png": true}
	otherModelExts   = map[string]bool{"gltf": true, "glb": true, "obj": true}
)

// Finding is one problem; Path is empty when it is about the upload as a whole.
type Finding struct {
	Code    Code   `json:"code"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
}

// Findings collects problems in the order the rules found them, one per code
// and path, at most MaxFindings.
type Findings struct {
	List      []Finding
	Truncated bool
	seen      map[string]bool
}

// Add records a finding unless path already has one with code.
func (f *Findings) Add(code Code, path, message string) {
	key := ""
	if path != "" {
		key = string(code) + "\x00" + path
		if f.seen[key] {
			return
		}
	}
	if len(f.List) >= MaxFindings {
		f.Truncated = true
		return
	}
	if key != "" {
		if f.seen == nil {
			f.seen = map[string]bool{}
		}
		f.seen[key] = true
	}
	f.List = append(f.List, Finding{Code: code, Path: path, Message: message})
}

func (f *Findings) Empty() bool { return len(f.List) == 0 }

// Messages returns one line per finding, "<code> <path>: <message>" or
// "<code>: <message>" without a path, then a line naming the ones cut off.
func (f *Findings) Messages() []string {
	out := make([]string, 0, len(f.List)+1)
	for _, finding := range f.List {
		out = append(out, finding.Line())
	}
	if f.Truncated {
		out = append(out, fmt.Sprintf("and more: only the first %d problems are listed", MaxFindings))
	}
	return out
}

// Line is the one-line form of a finding.
func (finding Finding) Line() string {
	if finding.Path == "" {
		return string(finding.Code) + ": " + finding.Message
	}
	return string(finding.Code) + " " + finding.Path + ": " + finding.Message
}

// CheckError reports a file list that failed the checks. Warnings are the
// plan's other warnings, which callers show alongside the errors.
type CheckError struct {
	Findings Findings
	Warnings []string
}

func (e *CheckError) Error() string {
	n := len(e.Findings.List)
	if n == 1 && !e.Findings.Truncated {
		return "the OpenUSD upload check found 1 error; fix it and run the upload again"
	}
	more := ""
	if e.Findings.Truncated {
		more = " or more"
	}
	return fmt.Sprintf("the OpenUSD upload check found %d%s errors; fix them and run the upload again", n, more)
}

// Errors lists the findings as lines, for callers that print them.
func (e *CheckError) Errors() []string { return e.Findings.Messages() }

func withoutGz(path string) string {
	if strings.HasSuffix(strings.ToLower(path), ".gz") {
		return path[:len(path)-3]
	}
	return path
}

func isDotOrSpace(r rune) bool {
	return r == '.' || r == 0xa0 || unicode.IsSpace(r)
}

// PathError is the reason one path cannot be stored by the gateway, or nil.
func PathError(path string) error {
	switch {
	case path == "":
		return fmt.Errorf("a file has an empty path")
	case strings.Contains(path, `\`):
		return fmt.Errorf("path %q may not contain '\\'; use '/' between folders", path)
	case strings.Contains(path, ".."):
		return fmt.Errorf("path %q may not contain '..'", path)
	case strings.HasPrefix(path, "/"), strings.HasSuffix(path, "/"), strings.Contains(path, "//"):
		return fmt.Errorf("path %q has an empty folder or file name", path)
	}
	for _, r := range path {
		switch {
		case r < 0x20 || r == 0x7f:
			return fmt.Errorf("path %q contains a control character", path)
		case strings.ContainsRune(unstorableCharacters, r):
			return fmt.Errorf("path %q may not contain %q", path, r)
		case r > 0xff:
			return fmt.Errorf("path %q has characters outside Latin-1, which cannot be stored", path)
		}
	}
	for _, segment := range strings.Split(path, "/") {
		runes := []rune(segment)
		if isDotOrSpace(runes[0]) || isDotOrSpace(runes[len(runes)-1]) {
			return fmt.Errorf("path %q has a folder or file name that starts or ends with a dot or a space", path)
		}
		if err := model.SafeSegment(segment); err != nil {
			return fmt.Errorf("path %q: %w", path, err)
		}
	}
	if len([]rune(withoutGz(path))) > MaxPathLength {
		return fmt.Errorf("path %q is too long: a path may be at most %d characters", path, MaxPathLength)
	}
	return nil
}

// CheckPaths applies the path rules the gateway applies to every OpenUSD
// upload: the file count, PathError, the reserved names and paths that would
// be stored under one name.
func CheckPaths(paths []string, findings *Findings) {
	if len(paths) > MaxFiles {
		findings.Add(TooManyFiles, "", fmt.Sprintf("found %d files; an OpenUSD upload may hold at most %d files in total; package the asset as one .usdz instead", len(paths), MaxFiles))
		return
	}
	seen := map[string]string{}
	for _, path := range paths {
		if err := PathError(path); err != nil {
			findings.Add(PathInvalid, path, err.Error())
			continue
		}
		stored := strings.ToLower(withoutGz(path))
		if !IsNested(path) && reservedNames[stored] {
			findings.Add(NameReserved, path, fmt.Sprintf("%s is reserved for the conversion's own reports; rename it", path))
			continue
		}
		if other, dup := seen[stored]; dup {
			if other == path {
				findings.Add(DuplicateFile, path, fmt.Sprintf("duplicate file %s in the upload", path))
			} else {
				findings.Add(DuplicateFile, path, fmt.Sprintf("%s and %s would be stored under the same name (names differing only by case or a .gz suffix collide); rename one", other, path))
			}
			continue
		}
		seen[stored] = path
	}
}

// CheckSet applies the rules of the kind's upload to files: a non-empty list,
// the paths, sizes above zero, no pre-compressed OpenUSD file, no second
// model, no name the gateway writes itself, and exactly one OpenUSD file at
// the top level. An ego keeps its ego.json; it is never batched, so only its
// OpenUSD files may not be pre-compressed.
func CheckSet(kind Kind, files []FileEntry, findings *Findings) {
	if len(files) == 0 {
		findings.Add(NoFiles, "", "no files to upload")
		return
	}
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	CheckPaths(paths, findings)
	var usd, otherModels []string
	for _, f := range files {
		path := f.Path
		lower := strings.ToLower(path)
		switch {
		case IsPreCompressed(path):
			findings.Add(FilePreCompressed, path, fmt.Sprintf("%s is a pre-compressed OpenUSD file; upload the file itself", path))
		case ExtensionOf(path) != "":
			usd = append(usd, path)
		case kind != Ego && strings.HasSuffix(lower, ".gz"):
			findings.Add(FilePreCompressed, path, fmt.Sprintf("%s is pre-compressed; send it uncompressed", path))
		}
		if f.Size <= 0 {
			findings.Add(FileEmpty, path, fmt.Sprintf("%s is empty; empty files cannot be uploaded", path))
		}
		if IsNested(path) {
			continue
		}
		if serverOwnedNames[lower] && (kind != Ego || lower != "ego.json") {
			findings.Add(NameReserved, path, fmt.Sprintf("%s is written by the gateway; leave it out of the upload", path))
		}
		if ext := extensionOf(withoutGz(path)); otherModelExts[ext] {
			otherModels = append(otherModels, path)
		}
	}
	roots := RootCandidates(usd)
	switch {
	case len(roots) == 0:
		shown := usd
		if len(shown) > 5 {
			shown = shown[:5]
		}
		findings.Add(ModelMissing, "", fmt.Sprintf("no OpenUSD file (.usd, .usda, .usdc, .usdz) at the top level of the upload (found %s); the root layer must sit at the top, with the layers it references in subfolders", strings.Join(shown, ", ")))
	case len(roots) > 1:
		findings.Add(MultipleModels, "", fmt.Sprintf("found %d OpenUSD files at the top level (%s); exactly one root layer may sit at the top; put the layers it references in subfolders or package the asset as one .usdz", len(roots), strings.Join(roots, ", ")))
	}
	for _, other := range otherModels {
		findings.Add(MultipleModels, other, fmt.Sprintf("%s is a second model beside the OpenUSD upload; upload one model, OpenUSD or glTF, not both", other))
	}
}

func extensionOf(path string) string {
	name := path[strings.LastIndex(path, "/")+1:]
	dot := strings.LastIndex(name, ".")
	if dot < 0 {
		return ""
	}
	return strings.ToLower(name[dot+1:])
}
