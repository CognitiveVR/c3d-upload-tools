package usd

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/gateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/localfile"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/model"
)

// Plan is everything an OpenUSD upload sends from a directory, read without
// any network call. Files is sorted by path and holds every file the upload
// lists; Root is the one OpenUSD file at the top level and Format its
// extension. Excluded names (a scene's screenshot and settings.json, an
// object's thumbnail) are not in Files; callers add them as parts themselves.
type Plan struct {
	Dir        string
	Kind       Kind
	Root       LocalFile
	Format     string
	Files      []LocalFile
	TotalBytes int64
	Skipped    []string
	Warnings   []string
}

// Options shape PlanDir. Exclude names top-level files to leave out of the
// list; ExcludeDirs names top-level directories to leave out.
type Options struct {
	Kind        Kind
	Exclude     []string
	ExcludeDirs []string
}

// PlanDir walks dir, applies the gateway's file-list rules and the content
// checks, and warns about sizes. A list that fails the rules comes back as a
// *CheckError; any other error is a problem reading the directory.
func PlanDir(dir string, opts Options) (*Plan, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	walked, skipped, warnings, err := Walk(abs)
	if err != nil {
		return nil, err
	}
	p := &Plan{Dir: abs, Kind: opts.Kind, Skipped: skipped, Warnings: warnings}
	for _, f := range walked {
		if excluded(f.Path, opts) {
			continue
		}
		p.Files = append(p.Files, f)
		p.TotalBytes += f.Size
	}

	var findings Findings
	CheckSet(opts.Kind, Entries(p.Files), &findings)
	if findings.Empty() {
		for _, f := range p.Files {
			finding, err := CheckContent(f.Path, f.AbsPath)
			if err != nil {
				return nil, err
			}
			if finding != nil {
				findings.Add(finding.Code, finding.Path, finding.Message)
			}
		}
	}
	if !findings.Empty() {
		return nil, &CheckError{Findings: findings, Warnings: p.Warnings}
	}

	root := RootCandidates(Paths(p.Files))[0]
	for _, f := range p.Files {
		if f.Path == root {
			p.Root = f
		}
	}
	p.Format = ExtensionOf(root)
	if p.Format == "usdz" && len(p.Files) > 1 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("%s is a self-contained package; the %d other files in %s are uploaded beside it", root, len(p.Files)-1, abs))
	}

	var sized []model.SizedFile
	for _, f := range p.Files {
		sized = append(sized, model.SizedFile{Name: f.Path, Bytes: f.Size})
	}
	p.Warnings = append(p.Warnings, model.SizeWarnings(sized, p.TotalBytes)...)
	return p, nil
}

func excluded(path string, opts Options) bool {
	if IsNested(path) {
		top := path[:strings.Index(path, "/")]
		for _, d := range opts.ExcludeDirs {
			if top == d {
				return true
			}
		}
		return false
	}
	for _, name := range opts.Exclude {
		if path == name {
			return true
		}
	}
	return false
}

// Parts returns one multipart part per file under field, in order, each
// opened inside the plan's directory so a path component swapped for a link
// is refused.
func (p *Plan) Parts(field string) []gateway.Part {
	parts := make([]gateway.Part, 0, len(p.Files))
	for _, f := range p.Files {
		parts = append(parts, partOf(f))
	}
	return parts
}

// partOf is f as a part under field "file", opened inside its directory.
func partOf(f LocalFile) gateway.Part {
	return localfile.PartIn("file", f.Dir, localfile.File{Name: f.Path, Path: f.AbsPath, Size: f.Size})
}

// Entries returns the gateway's file list for the plan.
func (p *Plan) Entries() []FileEntry { return Entries(p.Files) }

// ManifestField is the form field the single-request routes read the file
// list from, so a part the multipart parser dropped is noticed.
const ManifestField = "uploadManifest"

// ManifestJSON is the uploadManifest value for files: {"files":[{"path","size"}]}.
func ManifestJSON(files []FileEntry) []byte {
	if files == nil {
		files = []FileEntry{}
	}
	data, err := json.Marshal(struct {
		Files []FileEntry `json:"files"`
	}{files})
	if err != nil {
		panic(err)
	}
	return data
}

// ManifestPart is the uploadManifest form field as a multipart part.
func ManifestPart(files []FileEntry) gateway.Part {
	return gateway.BytesPart(ManifestField, "", "application/json", ManifestJSON(files))
}

// Batches splits files into batches in order, each holding at most maxFiles
// files and maxBytes bytes, except that a file larger than maxBytes is a
// batch of its own. A limit of zero or less means no limit.
func Batches(files []LocalFile, maxFiles int, maxBytes int64) [][]LocalFile {
	var batches [][]LocalFile
	var current []LocalFile
	var bytes int64
	flush := func() {
		if len(current) > 0 {
			batches = append(batches, current)
			current, bytes = nil, 0
		}
	}
	for _, f := range files {
		tooMany := maxFiles > 0 && len(current) >= maxFiles
		tooBig := maxBytes > 0 && len(current) > 0 && bytes+f.Size > maxBytes
		if tooMany || tooBig {
			flush()
		}
		current = append(current, f)
		bytes += f.Size
	}
	flush()
	return batches
}
