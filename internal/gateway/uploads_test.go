package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/fakegateway"
)

func usdRequest(sceneID string) StartRequest {
	return StartRequest{
		Target: Target{Kind: "scene", SceneID: sceneID}, SceneName: "Lobby", Scale: 1, SDKVersion: "cli-go-vtest",
		Files: []UploadFile{{Path: "Root.usda", Size: 10}, {Path: "Props/Shield.usda", Size: 20}},
	}
}

func bytesPart(path string, data []byte) Part {
	return BytesPart("file", path, "application/octet-stream", data)
}

func TestStartUploadSendsTheListAndAnswersSingle(t *testing.T) {
	fake := fakegateway.New(t)
	client := New(fake.URL(), fake.Key(), "test", nil)
	answer, err := client.StartUpload(context.Background(), usdRequest(""), "")
	if err != nil {
		t.Fatal(err)
	}
	if answer.Flow != FlowSingle || answer.Format != "usd" || answer.Next.Method != http.MethodPost || answer.Next.URL != "/v0/scenes" || answer.Limits.MaxFileBytes == 0 {
		t.Errorf("answer = %+v", answer)
	}
	sent := fake.Requests()[0]
	if sent.Method != http.MethodPost || sent.Path != "/v0/uploads" || sent.Header.Get("Content-Type") != "application/json" || sent.Header.Get(IdempotencyKeyHeader) != "" {
		t.Errorf("request = %+v", sent)
	}
	want := `{"target":{"kind":"scene"},"sceneName":"Lobby","scale":1,"sdkVersion":"cli-go-vtest","files":[{"path":"Root.usda","size":10},{"path":"Props/Shield.usda","size":20}]}`
	if string(sent.Body) != want {
		t.Errorf("body = %s\nwant %s", sent.Body, want)
	}
}

func TestStartUploadBatchedCarriesTheKeyAndTheUpload(t *testing.T) {
	fake := fakegateway.New(t)
	fake.SetBatchedThresholds(1, 1<<30, 500<<20)
	client := New(fake.URL(), fake.Key(), "test", nil)
	answer, err := client.StartUpload(context.Background(), usdRequest(""), "cli-abc")
	if err != nil {
		t.Fatal(err)
	}
	if answer.Flow != FlowBatched || answer.UploadID == "" || answer.SceneID == "" || answer.Version != 1 || answer.Completed {
		t.Errorf("answer = %+v", answer)
	}
	if want := "/v0/uploads/" + answer.SceneID + "/" + answer.UploadID + "/files?version=1"; answer.Next.Method != http.MethodPut || answer.Next.URL != want {
		t.Errorf("next = %+v, want PUT %s", answer.Next, want)
	}
	if got := fake.Requests()[0].Header.Get(IdempotencyKeyHeader); got != "cli-abc" {
		t.Errorf("Idempotency-Key = %q", got)
	}
	again, err := client.StartUpload(context.Background(), usdRequest(""), "cli-abc")
	if err != nil || again.UploadID != answer.UploadID {
		t.Errorf("repeat = %+v, %v; want the same upload", again, err)
	}
	other := usdRequest("")
	other.SceneName = "Other"
	_, err = client.StartUpload(context.Background(), other, "cli-abc")
	var gerr *Error
	if !errors.As(err, &gerr) || gerr.Code != "IDEMPOTENCY_KEY_REUSED" || gerr.Kind != FilesRejected || ExitCode(err) != 4 {
		t.Errorf("reused key: %v", err)
	}
}

func TestStartUploadRejectedListCarriesEveryFinding(t *testing.T) {
	fake := fakegateway.New(t)
	client := New(fake.URL(), fake.Key(), "test", nil)
	req := usdRequest("")
	req.Files = []UploadFile{{Path: "a#b.usda", Size: 1}, {Path: "Props/x.png", Size: 0}}
	_, err := client.StartUpload(context.Background(), req, "")
	var gerr *Error
	if !errors.As(err, &gerr) {
		t.Fatalf("err = %v", err)
	}
	if gerr.Kind != FilesRejected || gerr.Code != "INVALID_FILES" || gerr.StatusCode != 400 || len(gerr.Findings) != 3 {
		t.Fatalf("error = %+v", gerr)
	}
	codes := []string{gerr.Findings[0].Code + "|" + gerr.Findings[0].Path, gerr.Findings[1].Code + "|" + gerr.Findings[1].Path, gerr.Findings[2].Code + "|" + gerr.Findings[2].Path}
	if want := []string{"PATH_INVALID|a#b.usda", "FILE_EMPTY|Props/x.png", "MODEL_MISSING|"}; !slices.Equal(codes, want) {
		t.Errorf("findings = %v, want %v", codes, want)
	}
	text := gerr.UserMessage()
	if !strings.HasPrefix(text, gerr.Message+"\n") || !strings.Contains(text, "PATH_INVALID a#b.usda: ") || !strings.Contains(text, "\nMODEL_MISSING: ") {
		t.Errorf("UserMessage = %q", text)
	}
	if message, hint := gerr.MessageAndHint(); hint != "" || message != text {
		t.Errorf("MessageAndHint = %q, %q", message, hint)
	}
}

func TestValidateUploadDecodesTheDryRun(t *testing.T) {
	fake := fakegateway.New(t)
	client := New(fake.URL(), fake.Key(), "test", nil)
	answer, err := client.ValidateUpload(context.Background(), usdRequest(""))
	if err != nil {
		t.Fatal(err)
	}
	if !answer.Valid || answer.Flow != FlowSingle || answer.Format != "usd" || answer.RootFile != "Root.usda" || answer.FileCount != 2 || answer.TotalBytes != 30 || len(answer.Errors) != 0 {
		t.Errorf("answer = %+v", answer)
	}
	if fake.Requests()[0].Path != "/v0/uploads/validate" {
		t.Errorf("path = %s", fake.Requests()[0].Path)
	}
	req := usdRequest("")
	req.Files = []UploadFile{{Path: "Props/only.usda", Size: 1}}
	answer, err = client.ValidateUpload(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if answer.Valid || answer.Flow != "" || answer.RootFile != "" || len(answer.Errors) != 1 || answer.Errors[0].Code != "MODEL_MISSING" {
		t.Errorf("invalid answer = %+v", answer)
	}
}

func TestPutBatchSendsPartsAsPathsAndReportsCompletion(t *testing.T) {
	fake := fakegateway.New(t)
	fake.SetBatchedThresholds(1, 1<<30, 500<<20)
	client := New(fake.URL(), fake.Key(), "test", nil)
	req := usdRequest("")
	root := []byte("#usda 1.0\n")
	shield := []byte("#usda 1.0\nx")
	req.Files = []UploadFile{{Path: "Root.usda", Size: int64(len(root))}, {Path: "Props/Shield.usda", Size: int64(len(shield))}}
	start, err := client.StartUpload(context.Background(), req, "")
	if err != nil {
		t.Fatal(err)
	}
	path, query, err := client.RelativeNext(start.Next.URL)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/uploads/"+start.SceneID+"/"+start.UploadID+"/files" || query.Get("version") != "1" {
		t.Fatalf("relative next = %s %v", path, query)
	}
	first, err := client.PutBatch(context.Background(), path, query, []Part{bytesPart("Props/Shield.usda", shield)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Completed || first.Stored != 1 || first.Remaining != 1 || !slices.Equal(first.Missing, []string{"Root.usda"}) {
		t.Errorf("first = %+v", first)
	}
	last, err := client.PutBatch(context.Background(), path, query, []Part{bytesPart("Root.usda", root)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !last.Completed || last.Stored != 1 || last.Remaining != 0 || last.UploadID != start.UploadID || last.Version != 1 {
		t.Errorf("last = %+v", last)
	}
	sent := fake.Requests()[1]
	if sent.Method != http.MethodPut || sent.Query.Get("version") != "1" || len(sent.Parts) != 1 || sent.Parts[0].Filename != "Props/Shield.usda" || sent.ContentLength <= 0 {
		t.Errorf("batch request = %+v", sent)
	}
	uploads := fake.BatchedUploads()
	if len(uploads) != 1 || !uploads[0].Completed || len(uploads[0].Batches) != 2 {
		t.Errorf("uploads = %+v", uploads)
	}
}

func TestPutBatchErrorsAreCodedAndRetryable(t *testing.T) {
	fake := fakegateway.New(t)
	fake.SetBatchedThresholds(1, 1<<30, 500<<20)
	client := New(fake.URL(), fake.Key(), "test", nil)
	start, err := client.StartUpload(context.Background(), usdRequest(""), "")
	if err != nil {
		t.Fatal(err)
	}
	path, query, _ := client.RelativeNext(start.Next.URL)
	ctx := context.Background()

	_, err = client.PutBatch(ctx, path, query, []Part{bytesPart("Other.usda", []byte("#usda 1.0"))}, nil)
	var gerr *Error
	if !errors.As(err, &gerr) || gerr.Code != "FILE_NOT_LISTED" || gerr.Kind != FilesRejected || IsRetryableBatchError(err) {
		t.Errorf("unlisted: %v", err)
	}
	_, err = client.PutBatch(ctx, path, query, []Part{bytesPart("Root.usda", []byte("#usda 1.0 too long"))}, nil)
	if !errors.As(err, &gerr) || gerr.Code != "FILE_SIZE_MISMATCH" || !strings.Contains(gerr.UserMessage(), "Root.usda") {
		t.Errorf("size mismatch: %v", err)
	}
	_, err = client.PutBatch(ctx, path, query, []Part{bytesPart("Root.usda", []byte("not usd!!!"))}, nil)
	if !errors.As(err, &gerr) || gerr.Code != "FILE_INVALID" {
		t.Errorf("content: %v", err)
	}

	fake.FailBatchOnce(http.StatusServiceUnavailable, "FINISH_FAILED")
	_, err = client.PutBatch(ctx, path, query, []Part{bytesPart("Root.usda", []byte("#usda 1.0\n"))}, nil)
	if !errors.As(err, &gerr) || gerr.Code != "FINISH_FAILED" || gerr.Kind != ServerError || gerr.RetryAfter != "5" || !IsRetryableBatchError(err) {
		t.Errorf("finish failed: %+v", gerr)
	}
	if d := client.RetryDelay(1, err); d != 5*time.Second {
		t.Errorf("RetryDelay = %v, want 5s from Retry-After", d)
	}
	if !strings.Contains(gerr.UserMessage(), "send this batch again") {
		t.Errorf("message = %q", gerr.UserMessage())
	}

	_, err = client.PutBatch(ctx, "/uploads/"+start.SceneID+"/00000000-0000-4000-8000-000000000000/files", query, []Part{bytesPart("Root.usda", []byte("#usda 1.0\n"))}, nil)
	if !errors.As(err, &gerr) || gerr.Code != "NOT_FOUND" || ExitCode(err) != 3 {
		t.Errorf("unknown upload: %v", err)
	}

	fake.FailStartOnce(http.StatusConflict, "START_IN_PROGRESS")
	_, err = client.StartUpload(ctx, usdRequest(""), "k")
	if !errors.As(err, &gerr) || gerr.Code != "START_IN_PROGRESS" || !IsRetryableBatchError(err) {
		t.Errorf("start in progress: %v", err)
	}
	fake.FailStartOnce(http.StatusServiceUnavailable, "UNAVAILABLE")
	_, err = client.StartUpload(ctx, usdRequest(""), "k")
	if !errors.As(err, &gerr) || gerr.Code != "UNAVAILABLE" || !IsRetryableBatchError(err) {
		t.Errorf("unavailable: %v", err)
	}
	if IsRetryableBatchError(errors.New("plain")) || IsRetryableBatchError(&Error{Kind: Conflict, StatusCode: 409, Code: "OTHER"}) {
		t.Error("plain errors and other conflicts are not retryable")
	}
	if !IsRetryableBatchError(&Error{Kind: Network}) || !IsRetryableBatchError(&Error{Kind: ServerError, StatusCode: 429}) {
		t.Error("network and 429 are retryable")
	}
}

func TestRelativeNextRefusesOtherHostsAndPaths(t *testing.T) {
	client := New("https://data.c3ddev.com/v0", "k", "test", nil)
	for _, next := range []string{"https://evil.example/v0/scenes", "/v1/scenes", "/scenes", "v0/scenes", "/v0"} {
		if _, _, err := client.RelativeNext(next); err == nil {
			t.Errorf("RelativeNext(%q) accepted", next)
		}
	}
	for _, next := range []string{"/v0/scenes", "https://data.c3ddev.com/v0/scenes/x?version=2", "/v0/objects/s/m?version=3"} {
		path, query, err := client.RelativeNext(next)
		if err != nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "/v0") {
			t.Errorf("RelativeNext(%q) = %q %v %v", next, path, query, err)
		}
	}
	path, query, err := client.RelativeNext("/v0/objects/s/m?version=3")
	if err != nil || path != "/objects/s/m" || query.Get("version") != "3" {
		t.Errorf("object next = %q %v %v", path, query, err)
	}
}

func TestJSONErrorsOnOtherRoutesKeepTheirKinds(t *testing.T) {
	cases := []struct {
		status int
		code   string
		kind   ErrorKind
		exit   int
	}{
		{401, "UNAUTHORIZED", Unauthorized, 2},
		{403, "FORBIDDEN", Forbidden, 2},
		{404, "NOT_FOUND", NotFound, 3},
		{400, "INVALID_REQUEST", FilesRejected, 4},
		{400, "FILE_INVALID", FilesRejected, 4},
		{503, "UNAVAILABLE", ServerError, 1},
		{500, "INTERNAL_ERROR", ServerError, 1},
		{409, "START_IN_PROGRESS", Conflict, 1},
	}
	for _, c := range cases {
		body := []byte(`{"code":"` + c.code + `","message":"Something about it."}`)
		e := newStatusError("POST", "/uploads", c.status, body, "application/json", true)
		if e.Kind != c.kind || e.Code != c.code || e.Message != "Something about it." || ExitCode(e) != c.exit {
			t.Errorf("%d %s: kind %v code %q exit %d", c.status, c.code, e.Kind, e.Code, ExitCode(e))
		}
		if c.kind == FilesRejected {
			continue
		}
		if msg := e.UserMessage(); !strings.Contains(msg, "Something about it.") {
			t.Errorf("%d %s: UserMessage %q does not carry the gateway's message", c.status, c.code, msg)
		}
	}
	if e := newStatusError("POST", "/uploads", 401, []byte(`{"code":"UNAUTHORIZED","message":"Key expired."}`), "application/json", false); e.Kind != KeyExpired {
		t.Errorf("an expired key in JSON is still KeyExpired: %v", e.Kind)
	}
	if e := newStatusError("GET", "/scenes/x", 401, nil, "", true); e.Kind != SceneNotAccessible || e.Code != "" {
		t.Errorf("plain empty 401 is unchanged: %v %q", e.Kind, e.Code)
	}
	if e := newStatusError("GET", "/scenes/x", 400, []byte(`{"notcode":1}`), "application/json", true); e.Code != "" || e.Kind != ClientError {
		t.Errorf("JSON without a code is a plain body: %v %q", e.Kind, e.Code)
	}
}

func TestBytesPartWithoutAFilenameIsAFormField(t *testing.T) {
	parts := []Part{BytesPart("uploadManifest", "", "application/json", []byte(`{"files":[]}`)), bytesPart("Root.usda", []byte("#usda"))}
	body, _, length, err := NewMultipartBody(parts, "BOUNDARY")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(body)
	if err != nil || int64(len(data)) != length {
		t.Fatalf("read %d bytes (want %d): %v", len(data), length, err)
	}
	text := string(data)
	if !strings.Contains(text, `Content-Disposition: form-data; name="uploadManifest"`+"\r\n") || strings.Contains(text, `name="uploadManifest"; filename`) {
		t.Errorf("field header missing or has a filename:\n%s", text)
	}
	if !strings.Contains(text, `form-data; name="file"; filename="Root.usda"`) {
		t.Errorf("file header:\n%s", text)
	}
	if !bytes.Contains(data, []byte(`{"files":[]}`)) {
		t.Error("field content missing")
	}
}

func TestRouteSegmentsDecodeTheGatewaysEscaping(t *testing.T) {
	got := RouteSegments("/objects/p12-abc/Blue%20Shield%20%28v2%29")
	if want := []string{"objects", "p12-abc", "Blue Shield (v2)"}; !slices.Equal(got, want) {
		t.Errorf("segments = %q, want %q", got, want)
	}
	client := New("https://data.c3ddev.com/v0", "k", "test", nil)
	path, query, err := client.RelativeNext("https://data.c3ddev.com/v0/objects/s/My%20Chair?version=3")
	if err != nil || path != "/objects/s/My%20Chair" || query.Get("version") != "3" {
		t.Errorf("RelativeNext = %q %v %v", path, query, err)
	}
}
