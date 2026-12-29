// Package usd plans an OpenUSD upload: a directory tree of layers and
// textures sent under their relative paths, checked locally by the rules the
// gateway's /v0/uploads route applies.
package usd

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/model"
)

// FileEntry is one file as the gateway lists it: its path relative to the
// upload root with '/' separators, and its size in bytes.
type FileEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// LocalFile is a FileEntry with the absolute path it is read from and the
// directory its Path is relative to.
type LocalFile struct {
	FileEntry
	AbsPath string
	Dir     string
	ModTime time.Time
}

// Extensions are the OpenUSD extensions, without the dot.
var Extensions = []string{"usd", "usda", "usdc", "usdz"}

// ExtensionOf returns the lowercase OpenUSD extension of path without the
// dot, or empty when path is not an OpenUSD file. A trailing .gz is not
// stripped: see IsPreCompressed.
func ExtensionOf(path string) string {
	name := path[strings.LastIndex(path, "/")+1:]
	dot := strings.LastIndex(name, ".")
	if dot < 0 || dot == len(name)-1 {
		return ""
	}
	ext := strings.ToLower(name[dot+1:])
	for _, e := range Extensions {
		if e == ext {
			return ext
		}
	}
	return ""
}

// IsPreCompressed reports a gzipped OpenUSD file such as scene.usda.gz.
func IsPreCompressed(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, ".gz") && ExtensionOf(lower[:len(lower)-3]) != ""
}

// IsNested reports whether path is below a subdirectory.
func IsNested(path string) bool { return strings.Contains(path, "/") }

// RootCandidates returns the OpenUSD files at the top level, in order.
func RootCandidates(paths []string) []string {
	var roots []string
	for _, p := range paths {
		if !IsNested(p) && ExtensionOf(p) != "" {
			roots = append(roots, p)
		}
	}
	return roots
}

// ContainsUSD reports whether any regular, non-hidden file below dir, at any
// depth, is an OpenUSD file. Symbolic links are not followed.
func ContainsUSD(dir string) (bool, error) {
	found := false
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		if model.IsSystemFile(d.Name()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && ExtensionOf(d.Name()) != "" {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found, err
}

// Walk lists every regular, non-hidden file below dir with its path relative
// to dir, sorted by path. Hidden entries and system files are left out
// silently; symbolic links and other non-regular entries are listed in
// skipped with a warning and never followed.
func Walk(dir string) (files []LocalFile, skipped []string, warnings []string, err error) {
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		slash := filepath.ToSlash(rel)
		if model.IsSystemFile(d.Name()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		switch {
		case d.IsDir():
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			skipped = append(skipped, slash)
			warnings = append(warnings, fmt.Sprintf("skipping %s: it is a symbolic link; only regular files are uploaded", slash))
			return nil
		case !d.Type().IsRegular():
			skipped = append(skipped, slash)
			warnings = append(warnings, fmt.Sprintf("skipping %s: it is not a regular file", slash))
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files = append(files, LocalFile{FileEntry: FileEntry{Path: slash, Size: info.Size()}, AbsPath: path, Dir: dir, ModTime: info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	sort.Strings(skipped)
	return files, skipped, warnings, nil
}

// Paths returns the paths of files, in order.
func Paths(files []LocalFile) []string {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	return paths
}

// Entries returns the FileEntry of every file, in order.
func Entries(files []LocalFile) []FileEntry {
	entries := make([]FileEntry, len(files))
	for i, f := range files {
		entries[i] = f.FileEntry
	}
	return entries
}
