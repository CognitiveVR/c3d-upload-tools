package fakegateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// The /v0/uploads routes of cvr-se-upload: a start that validates a file
// list and answers the flow, a dry run, and the batches of a batched upload.

const (
	defaultBatchedAboveFiles     = 1000
	defaultBatchedAboveBytes     = 1 << 30
	defaultBatchedAboveFileBytes = 500 << 20
	defaultMaxRequestBytes       = 3 << 30
	batchOverheadBytes           = 1 << 20
	recommendedBatchBytes        = 64 << 20
	recommendedBatchFiles        = 200
	maxUploadFiles               = 20_000
	maxMissingNamed              = 100
)

// UploadFile is one entry of a start's file list.
type UploadFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type uploadLimits struct {
	MaxFiles              int   `json:"maxFiles"`
	MaxFileBytes          int64 `json:"maxFileBytes"`
	MaxRequestBytes       int64 `json:"maxRequestBytes"`
	RecommendedBatchBytes int64 `json:"recommendedBatchBytes"`
	RecommendedBatchFiles int   `json:"recommendedBatchFiles"`
}

type batchedThresholds struct {
	files     int
	bytes     int64
	fileBytes int64
}

type uploadFinding struct {
	Code    string `json:"code"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
}

type jsonFailure struct {
	status int
	code   string
}

// batchedUpload is the fake's stored upload.
type batchedUpload struct {
	uploadID   string
	sceneID    string
	version    int
	kind       string
	objectName string
	files      []UploadFile
	stored     map[string]bool
	batches    [][]string
	completed  bool
	// finishPending is a finish held by HoldFinishOnce: the next PUT finds
	// the upload completed.
	finishPending bool
}

// RecordedBatchedUpload is a batched upload as the fake holds it: its file
// list, the parts of each batch in the order received, and whether every
// listed file arrived.
type RecordedBatchedUpload struct {
	UploadID   string
	SceneID    string
	Version    int
	Kind       string
	ObjectName string
	Files      []UploadFile
	Batches    [][]string
	Completed  bool
}

type startRecord struct {
	fingerprint string
	uploadID    string
}

type uploadRequest struct {
	Target struct {
		Kind     string `json:"kind"`
		SceneID  string `json:"sceneId"`
		Version  *int   `json:"version"`
		ObjectID string `json:"objectId"`
		Key      string `json:"key"`
	} `json:"target"`
	SceneName  string       `json:"sceneName"`
	Scale      *float64     `json:"scale"`
	SDKVersion string       `json:"sdkVersion"`
	Files      []UploadFile `json:"files"`
}

// SetBatchedThresholds lowers (or raises) the sizes above which an OpenUSD
// scene or object upload is batched: more than files files, more than
// totalBytes in total, or one file over fileBytes.
func (s *Server) SetBatchedThresholds(files int, totalBytes, fileBytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.thresholds = batchedThresholds{files: files, bytes: totalBytes, fileBytes: fileBytes}
}

// SetLimits sets what the start answers as limits, keeping the default for
// a zero argument: the request cap (the
// per-file cap is one MiB less) and the recommended batch sizes.
func (s *Server) SetLimits(maxRequestBytes, batchBytes int64, batchFiles int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limits := s.limitsLocked()
	if maxRequestBytes > 0 {
		limits.MaxRequestBytes, limits.MaxFileBytes = maxRequestBytes, maxRequestBytes-batchOverheadBytes
	}
	if batchBytes > 0 {
		limits.RecommendedBatchBytes = batchBytes
	}
	if batchFiles > 0 {
		limits.RecommendedBatchFiles = batchFiles
	}
	s.limits = &limits
}

// FailStartOnce answers the next POST /v0/uploads with a JSON error of status
// and code and a Retry-After header, writing nothing.
func (s *Server) FailStartOnce(status int, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startFailures = append(s.startFailures, jsonFailure{status: status, code: code})
}

// FailBatchOnce answers the next PUT batch with a JSON error of status and
// code and a Retry-After header. A FINISH_FAILED batch is stored first, as on
// the gateway; any other code stores nothing.
func (s *Server) FailBatchOnce(status int, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batchFailures = append(s.batchFailures, jsonFailure{status: status, code: code})
}

// HoldFinish answers the batch that stores the last listed file, and the
// next n-1 PUTs after it, with finishing instead of completed, as the
// gateway does while another request holds the finish; the PUT after those
// finds the upload completed.
func (s *Server) HoldFinish(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holdFinish += n
}

// DropPart makes the next single-request upload behave as if the part named
// path arrived empty, which the gateway's multipart parser drops without an
// error; only an uploadManifest field then reveals the loss.
func (s *Server) DropPart(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropParts = append(s.dropParts, path)
}

// BatchedUploads returns every batched upload started so far, in order.
func (s *Server) BatchedUploads() []RecordedBatchedUpload {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RecordedBatchedUpload, 0, len(s.batched))
	for _, u := range s.batched {
		rec := RecordedBatchedUpload{
			UploadID: u.uploadID, SceneID: u.sceneID, Version: u.version, Kind: u.kind, ObjectName: u.objectName,
			Files: slices.Clone(u.files), Completed: u.completed,
		}
		for _, b := range u.batches {
			rec.Batches = append(rec.Batches, slices.Clone(b))
		}
		out = append(out, rec)
	}
	return out
}

func (s *Server) limitsLocked() uploadLimits {
	if s.limits != nil {
		return *s.limits
	}
	return uploadLimits{
		MaxFiles: maxUploadFiles, MaxFileBytes: defaultMaxRequestBytes - batchOverheadBytes, MaxRequestBytes: defaultMaxRequestBytes,
		RecommendedBatchBytes: recommendedBatchBytes, RecommendedBatchFiles: recommendedBatchFiles,
	}
}

func (s *Server) thresholdsLocked() batchedThresholds {
	if s.thresholds.files > 0 {
		return s.thresholds
	}
	return batchedThresholds{files: defaultBatchedAboveFiles, bytes: defaultBatchedAboveBytes, fileBytes: defaultBatchedAboveFileBytes}
}

func writeJSONError(w http.ResponseWriter, status int, code, message string, findings []uploadFinding, truncated bool, retryAfter bool) {
	body := map[string]any{"code": code, "message": message}
	if findings != nil {
		body["errors"] = findings
		body["errorsTruncated"] = truncated
	}
	if retryAfter {
		w.Header().Set("Retry-After", "5")
	}
	data, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func isUSD(path string) bool {
	name := path[strings.LastIndex(path, "/")+1:]
	dot := strings.LastIndex(name, ".")
	if dot < 0 {
		return false
	}
	switch strings.ToLower(name[dot+1:]) {
	case "usd", "usda", "usdc", "usdz":
		return true
	}
	return false
}

func hasExt(path, ext string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSuffix(strings.ToLower(path), ".gz")), ext)
}

// formatOf is the gateway's: any OpenUSD file makes the upload OpenUSD, then
// a .glb, a .gltf, an .obj; empty with no model.
func formatOf(files []UploadFile) string {
	for _, f := range files {
		if isUSD(f.Path) || (strings.HasSuffix(strings.ToLower(f.Path), ".gz") && isUSD(f.Path[:len(f.Path)-3])) {
			return "usd"
		}
	}
	for _, ext := range []string{"glb", "gltf", "obj"} {
		for _, f := range files {
			if hasExt(f.Path, "."+ext) {
				return ext
			}
		}
	}
	return ""
}

// validateFiles is a reduced copy of the gateway's rules, independent of the
// CLI's own, so that a CLI bug cannot hide behind the fake.
func validateFiles(kind string, files []UploadFile, maxFileBytes int64) []uploadFinding {
	var findings []uploadFinding
	add := func(code, path, message string) {
		findings = append(findings, uploadFinding{Code: code, Path: path, Message: message})
	}
	if len(files) == 0 {
		add("NO_FILES", "", "No files included with upload.")
		return findings
	}
	if len(files) > maxUploadFiles {
		add("TOO_MANY_FILES", "", fmt.Sprintf("Found %d files. An OpenUSD upload may hold at most %d files in total.", len(files), maxUploadFiles))
		return findings
	}
	seen := map[string]string{}
	var roots []string
	usd := formatOf(files) == "usd"
	for _, f := range files {
		p := f.Path
		switch {
		case p == "":
			add("PATH_INVALID", p, "A file part has an empty filename.")
			continue
		case strings.Contains(p, `\`), strings.Contains(p, ".."), strings.HasPrefix(p, "/"), strings.HasSuffix(p, "/"), strings.Contains(p, "//"), strings.ContainsAny(p, "~<>\"?#%"):
			add("PATH_INVALID", p, "Filename '"+p+"' cannot be stored.")
			continue
		}
		stored := strings.ToLower(strings.TrimSuffix(strings.ToLower(p), ".gz"))
		if other, dup := seen[stored]; dup {
			add("DUPLICATE_FILE", p, "'"+other+"' and '"+p+"' would be stored under the same name.")
		}
		seen[stored] = p
		if f.Size <= 0 {
			add("FILE_EMPTY", p, "File '"+p+"' is empty; empty files cannot be uploaded.")
		}
		if f.Size > maxFileBytes {
			add("FILE_TOO_LARGE", p, fmt.Sprintf("File '%s' is %d bytes; it may be at most %d bytes.", p, f.Size, maxFileBytes))
		}
		if usd && strings.HasSuffix(strings.ToLower(p), ".gz") {
			add("FILE_PRE_COMPRESSED", p, "File '"+p+"' is pre-compressed; send it uncompressed.")
		}
		if !strings.Contains(p, "/") {
			if isUSD(p) {
				roots = append(roots, p)
			}
			if usd && kind != "ego" && (strings.EqualFold(p, "settings.json") || strings.EqualFold(p, "ego.json") || strings.EqualFold(p, "cvr_object_thumbnail.png")) {
				add("NAME_RESERVED", p, "File '"+p+"' is written by the server; leave it out of the upload.")
			}
			if usd && (hasExt(p, ".glb") || hasExt(p, ".gltf") || hasExt(p, ".obj")) {
				add("MULTIPLE_MODELS", p, "File '"+p+"' is a second model beside the OpenUSD upload; leave it out.")
			}
		}
	}
	switch {
	case !usd && formatOf(files) == "":
		add("MODEL_MISSING", "", "No model file in upload; send one .glb, .gltf, .obj or OpenUSD file.")
	case usd && len(roots) == 0:
		add("MODEL_MISSING", "", "No OpenUSD file at the top level of the upload; the root layer must be at the top.")
	case usd && len(roots) > 1:
		add("MULTIPLE_MODELS", "", fmt.Sprintf("Found %d OpenUSD files at the top level (%s); the upload must have exactly one root layer at the top.", len(roots), strings.Join(roots, ", ")))
	}
	return findings
}

func rootOf(files []UploadFile) string {
	for _, f := range files {
		if !strings.Contains(f.Path, "/") && isUSD(f.Path) {
			return f.Path
		}
	}
	return ""
}

func (s *Server) parseStart(r *http.Request) (uploadRequest, string) {
	var req uploadRequest
	rec := recordedFrom(r)
	if rec.Body == nil || json.Unmarshal(rec.Body, &req) != nil {
		return req, "The body is not valid JSON object."
	}
	switch req.Target.Kind {
	case "scene":
		if req.Target.Version != nil {
			return req, "'target.version' is not used for a scene: its upload always creates a new version."
		}
	case "object":
		if req.Target.ObjectID == "" {
			return req, "'target.objectId' is required."
		}
	case "ego":
		if req.Target.Key == "" {
			return req, "'target.key' is required."
		}
	default:
		return req, "'target.kind' must be \"scene\", \"object\" or \"ego\"."
	}
	if req.Target.Kind != "scene" && req.Target.SceneID == "" {
		return req, "'target.sceneId' is required."
	}
	if req.Target.Version != nil && *req.Target.Version < 1 {
		return req, "'target.version' must be a positive integer."
	}
	if len(req.Files) == 0 {
		return req, "'files' must be a non-empty array of {\"path\", \"size\"}."
	}
	return req, ""
}

// resolveStart checks the target's scene and version, as the gateway's key
// and version lookups do, answering their JSON errors.
func (s *Server) resolveStart(w http.ResponseWriter, req uploadRequest) (sceneID string, version Version, ok bool) {
	if req.Target.SceneID == "" {
		return "", Version{}, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	scene := s.findSceneLocked(req.Target.SceneID)
	if scene == nil {
		writeJSONError(w, http.StatusUnauthorized, "UNAUTHORIZED", "The request was refused with status 401.", nil, false, false)
		return "", Version{}, false
	}
	if req.Target.Kind == "scene" {
		return scene.ID, Version{}, true
	}
	var latest *Version
	for i := range scene.Versions {
		v := &scene.Versions[i]
		if req.Target.Version != nil && v.VersionNumber == *req.Target.Version {
			return scene.ID, *v, true
		}
		if latest == nil || v.VersionNumber > latest.VersionNumber {
			latest = v
		}
	}
	if req.Target.Version != nil || latest == nil {
		writeJSONError(w, http.StatusNotFound, "NOT_FOUND", "Scene version not found.", nil, false, false)
		return "", Version{}, false
	}
	return scene.ID, *latest, true
}

func (s *Server) startUpload(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	var fail *jsonFailure
	if len(s.startFailures) > 0 {
		fail = &s.startFailures[0]
		s.startFailures = s.startFailures[1:]
	}
	s.mu.Unlock()
	if fail != nil {
		writeJSONError(w, fail.status, fail.code, "The start was refused for the test.", nil, false, true)
		return
	}
	req, problem := s.parseStart(r)
	if problem != "" {
		writeJSONError(w, http.StatusBadRequest, "INVALID_REQUEST", problem, nil, false, false)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key != "" && (len(key) > 255 || strings.ContainsAny(key, " \t")) {
		writeJSONError(w, http.StatusBadRequest, "INVALID_REQUEST", "Idempotency-Key must be 1 to 255 printable ASCII characters without spaces.", nil, false, false)
		return
	}
	s.mu.Lock()
	limits := s.limitsLocked()
	thresholds := s.thresholdsLocked()
	s.mu.Unlock()
	findings := validateFiles(req.Target.Kind, req.Files, limits.MaxFileBytes)
	format := formatOf(req.Files)
	flow := s.flowOf(req, format, thresholds, limits)
	sceneID, version, ok := s.resolveStart(w, req)
	if !ok {
		return
	}
	if len(findings) > 0 {
		writeJSONError(w, http.StatusBadRequest, "INVALID_FILES", findings[0].Message, findings, false, false)
		return
	}
	if flow == "single" {
		writeJSON(w, map[string]any{
			"flow": "single", "format": format,
			"next":   map[string]string{"method": "POST", "url": singleURL(req, sceneID, version.VersionNumber)},
			"limits": limits,
		})
		return
	}
	s.startBatched(w, req, sceneID, version, key, limits)
}

func (s *Server) flowOf(req uploadRequest, format string, thresholds batchedThresholds, limits uploadLimits) string {
	if format != "usd" || req.Target.Kind == "ego" {
		return "single"
	}
	var total int64
	for _, f := range req.Files {
		total += max(0, f.Size)
		if f.Size > thresholds.fileBytes {
			return "batched"
		}
	}
	if len(req.Files) > thresholds.files || total > min(thresholds.bytes, limits.MaxFileBytes) {
		return "batched"
	}
	return "single"
}

func singleURL(req uploadRequest, sceneID string, version int) string {
	switch req.Target.Kind {
	case "object":
		return "/v0/objects/" + url.PathEscape(sceneID) + "/" + url.PathEscape(req.Target.ObjectID) + "?version=" + strconv.Itoa(version)
	case "ego":
		return "/v0/scenes/" + url.PathEscape(sceneID) + "/egos/" + url.PathEscape(req.Target.Key) + "?version=" + strconv.Itoa(version)
	}
	if sceneID == "" {
		return "/v0/scenes"
	}
	return "/v0/scenes/" + url.PathEscape(sceneID)
}

func fingerprintOf(req uploadRequest, sceneID string) string {
	files := slices.Clone(req.Files)
	slices.SortFunc(files, func(a, b UploadFile) int { return strings.Compare(a.Path, b.Path) })
	data, _ := json.Marshal(map[string]any{"target": req.Target, "sceneId": sceneID, "sceneName": req.SceneName, "scale": req.Scale, "sdkVersion": req.SDKVersion, "files": files})
	return string(data)
}

func (s *Server) startBatched(w http.ResponseWriter, req uploadRequest, sceneID string, version Version, key string, limits uploadLimits) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fingerprint := fingerprintOf(req, sceneID)
	if key != "" {
		if rec, ok := s.starts[key]; ok {
			if rec.fingerprint != fingerprint {
				writeJSONError(w, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED", "This Idempotency-Key was used for a different upload. Use a new key for each upload.", nil, false, false)
				return
			}
			for _, u := range s.batched {
				if u.uploadID == rec.uploadID {
					s.writeBatchedLocked(w, u, limits)
					return
				}
			}
		}
	}
	upload := &batchedUpload{uploadID: newSceneID(), kind: req.Target.Kind, files: slices.Clone(req.Files), stored: map[string]bool{}}
	switch {
	case req.Target.Kind == "object":
		upload.sceneID, upload.version, upload.objectName = sceneID, version.VersionNumber, req.Target.ObjectID
	case sceneID == "":
		upload.sceneID, upload.version = newSceneID(), 1
		s.scenes = append(s.scenes, Scene{ID: upload.sceneID, SDKFacingID: upload.sceneID, SceneName: req.SceneName, Versions: []Version{s.newVersionLocked(1)}})
	default:
		scene := s.findSceneLocked(sceneID)
		latest := 0
		for _, v := range scene.Versions {
			latest = max(latest, v.VersionNumber)
		}
		upload.sceneID, upload.version = sceneID, latest+1
		scene.Versions = append(scene.Versions, s.newVersionLocked(upload.version))
	}
	s.batched = append(s.batched, upload)
	if key != "" {
		if s.starts == nil {
			s.starts = map[string]startRecord{}
		}
		s.starts[key] = startRecord{fingerprint: fingerprint, uploadID: upload.uploadID}
	}
	s.writeBatchedLocked(w, upload, limits)
}

func (s *Server) writeBatchedLocked(w http.ResponseWriter, u *batchedUpload, limits uploadLimits) {
	w.Header().Set("X-Scene-Version", strconv.Itoa(u.version))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	data, _ := json.Marshal(map[string]any{
		"flow": "batched", "uploadId": u.uploadID, "format": "usd", "sceneId": u.sceneID, "version": u.version, "completed": u.completed,
		"next":   map[string]string{"method": "PUT", "url": "/v0/uploads/" + u.sceneID + "/" + u.uploadID + "/files?version=" + strconv.Itoa(u.version)},
		"limits": limits,
	})
	_, _ = w.Write(data)
}

func (s *Server) validateUpload(w http.ResponseWriter, r *http.Request) {
	req, problem := s.parseStart(r)
	if problem != "" {
		writeJSONError(w, http.StatusBadRequest, "INVALID_REQUEST", problem, nil, false, false)
		return
	}
	s.mu.Lock()
	limits := s.limitsLocked()
	thresholds := s.thresholdsLocked()
	s.mu.Unlock()
	if _, _, ok := s.resolveStart(w, req); !ok {
		return
	}
	findings := validateFiles(req.Target.Kind, req.Files, limits.MaxFileBytes)
	format := formatOf(req.Files)
	var total int64
	for _, f := range req.Files {
		total += max(0, f.Size)
	}
	if findings == nil {
		findings = []uploadFinding{}
	}
	var flow, formatValue, root any
	if format != "" {
		formatValue = format
	}
	if f := s.flowOf(req, format, thresholds, limits); len(findings) == 0 || f == "batched" {
		flow = f
	}
	if rootFile := rootOf(req.Files); rootFile != "" {
		root = rootFile
	}
	writeJSON(w, map[string]any{
		"valid": len(findings) == 0, "flow": flow, "format": formatValue, "rootFile": root, "fileCount": len(req.Files), "totalBytes": total,
		"errors": findings, "errorsTruncated": false, "limits": limits,
	})
}

func (s *Server) uploadBatch(w http.ResponseWriter, r *http.Request) {
	rec := recordedFrom(r)
	if rec.Parts == nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_REQUEST", "Expected multipart form upload.", nil, false, false)
		return
	}
	version := versionParam(r)
	if version < 1 {
		writeJSONError(w, http.StatusBadRequest, "INVALID_REQUEST", "The 'version' parameter is required.", nil, false, false)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var upload *batchedUpload
	for _, u := range s.batched {
		if u.uploadID == r.PathValue("uploadId") && u.sceneID == r.PathValue("sceneId") && u.version == version {
			upload = u
		}
	}
	if upload == nil {
		writeJSONError(w, http.StatusNotFound, "NOT_FOUND", "Unknown upload '"+r.PathValue("uploadId")+"'.", nil, false, false)
		return
	}
	if (upload.finishPending || upload.completed) && s.holdFinish > 0 {
		s.holdFinish--
		answer := batchAnswer(upload, len(rec.Parts))
		answer["completed"], answer["finishing"] = false, true
		writeJSON(w, answer)
		return
	}
	if upload.finishPending {
		upload.finishPending = false
		s.completeLocked(upload)
	}
	if upload.completed {
		writeJSON(w, batchAnswer(upload, 0))
		return
	}
	if len(rec.Parts) == 0 {
		writeJSONError(w, http.StatusBadRequest, "INVALID_REQUEST", "No files included with the batch.", nil, false, false)
		return
	}
	listed := map[string]int64{}
	for _, f := range upload.files {
		listed[f.Path] = f.Size
	}
	seen := map[string]bool{}
	for _, p := range rec.Parts {
		size, ok := listed[p.Filename]
		switch {
		case !ok:
			writeJSONError(w, http.StatusBadRequest, "FILE_NOT_LISTED", "File '"+p.Filename+"' is not in this upload's file list.", nil, false, false)
			return
		case size != p.Size:
			writeJSONError(w, http.StatusBadRequest, "FILE_SIZE_MISMATCH", fmt.Sprintf("File '%s' arrived with %d bytes; the upload lists %d. Send it again.", p.Filename, p.Size, size), nil, false, false)
			return
		case seen[p.Filename]:
			writeJSONError(w, http.StatusBadRequest, "INVALID_REQUEST", "File '"+p.Filename+"' is in the batch twice.", nil, false, false)
			return
		}
		seen[p.Filename] = true
		if problem := usdContentProblem(p); problem != "" {
			writeJSONError(w, http.StatusBadRequest, "FILE_INVALID", problem, nil, false, false)
			return
		}
	}
	var fail *jsonFailure
	if len(s.batchFailures) > 0 {
		fail = &s.batchFailures[0]
		s.batchFailures = s.batchFailures[1:]
	}
	if fail != nil && fail.code != "FINISH_FAILED" {
		writeJSONError(w, fail.status, fail.code, "The batch was refused for the test.", nil, false, true)
		return
	}
	var names []string
	for _, p := range rec.Parts {
		upload.stored[p.Filename] = true
		names = append(names, p.Filename)
	}
	upload.batches = append(upload.batches, names)
	if fail != nil {
		writeJSONError(w, fail.status, fail.code, "Finishing failed for the test. The files are stored; send this batch again.", nil, false, true)
		return
	}
	if len(upload.stored) == len(upload.files) {
		if s.holdFinish > 0 {
			s.holdFinish--
			upload.finishPending = true
			answer := batchAnswer(upload, len(rec.Parts))
			answer["finishing"] = true
			writeJSON(w, answer)
			return
		}
		s.completeLocked(upload)
	}
	writeJSON(w, batchAnswer(upload, len(rec.Parts)))
}

func (s *Server) completeLocked(upload *batchedUpload) {
	upload.completed = true
	if upload.kind == "object" {
		s.recordBatchedObjectLocked(upload)
	}
}

// recordBatchedObjectLocked makes the object's files visible to the object
// listing, as the gateway's finish writes the object's rows.
func (s *Server) recordBatchedObjectLocked(u *batchedUpload) {
	key := meshKey{versionKey{u.sceneID, u.version}, u.objectName}
	s.objectFiles[key] = nil
	for _, f := range u.files {
		s.objectFiles[key] = append(s.objectFiles[key], objectFile{Name: f.Path, Type: fileType(f.Path)})
	}
}

func usdContentProblem(p RecordedPart) string {
	name := strings.ToLower(p.Filename)
	switch {
	case strings.HasSuffix(name, ".usda") && !bytes.HasPrefix(p.Body, []byte("#usda")):
		return p.Filename + " is not a recognizable USD file (expected a #usda or PXR-USDC signature)."
	case strings.HasSuffix(name, ".usdc") && !bytes.HasPrefix(p.Body, []byte("PXR-USDC")):
		return p.Filename + " is not a recognizable USD file (expected a #usda or PXR-USDC signature)."
	case strings.HasSuffix(name, ".usdz") && !bytes.HasPrefix(p.Body, []byte("PK\x03\x04")):
		return p.Filename + " is not a valid .usdz archive (missing zip signature)."
	}
	return ""
}

func batchAnswer(u *batchedUpload, stored int) map[string]any {
	body := map[string]any{"uploadId": u.uploadID, "sceneId": u.sceneID, "version": u.version, "stored": stored, "completed": u.completed}
	if !u.completed {
		var missing []string
		for _, f := range u.files {
			if !u.stored[f.Path] {
				missing = append(missing, f.Path)
			}
		}
		body["remaining"] = len(missing)
		if len(missing) <= maxMissingNamed {
			body["missing"] = missing
		}
	}
	return body
}

// manifestProblem checks a single-request upload's parts against its
// uploadManifest field, as the gateway does, and applies DropPart. Empty
// when there is no manifest or every listed file arrived with its size.
func (s *Server) manifestProblem(rec Recorded) string {
	var manifestJSON []byte
	sizes := map[string]int64{}
	for _, p := range rec.Parts {
		if p.Field == "uploadManifest" && p.Filename == "" {
			manifestJSON = p.Body
			continue
		}
		sizes[p.Filename] = p.Size
	}
	if manifestJSON == nil {
		return ""
	}
	s.mu.Lock()
	dropped := s.dropParts
	s.dropParts = nil
	s.mu.Unlock()
	for _, d := range dropped {
		delete(sizes, d)
	}
	var manifest struct {
		Files []UploadFile `json:"files"`
	}
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		return "uploadManifest is not valid JSON."
	}
	var missing []string
	for _, f := range manifest.Files {
		got, ok := sizes[f.Path]
		switch {
		case !ok:
			missing = append(missing, f.Path)
		case got != f.Size:
			return fmt.Sprintf("File '%s' arrived with %d bytes; uploadManifest lists %d. Upload again.", f.Path, got, f.Size)
		}
	}
	if len(missing) > 0 {
		return fmt.Sprintf("%d file(s) listed in uploadManifest did not arrive: %s. Upload again.", len(missing), strings.Join(missing, ", "))
	}
	return ""
}
