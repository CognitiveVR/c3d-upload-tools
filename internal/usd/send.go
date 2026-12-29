package usd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/gateway"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/ui"
)

const (
	// DefaultParallel is how many batches are in flight at once.
	DefaultParallel = 3
	// maxAttempts bounds the sends of one batch, and of one start.
	maxAttempts = 5
	// finishAttempts bounds how often a batch answered finishing is sent
	// again, finishDelay apart: the gateway's finish can take minutes.
	finishAttempts = 30
	finishDelay    = 10 * time.Second
	// maxMissingNamed is how many missing files an incomplete upload names.
	maxMissingNamed = 10
)

// StartFiles is the file list a start carries for plan.
func StartFiles(plan *Plan) []gateway.UploadFile {
	files := make([]gateway.UploadFile, len(plan.Files))
	for i, f := range plan.Files {
		files[i] = gateway.UploadFile{Path: f.Path, Size: f.Size}
	}
	return files
}

type keyedFile struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"modTime"`
}

// IdempotencyKey identifies what a start asks for: the target, the scene
// name, scale and sdkVersion (everything the gateway's fingerprint of the
// request covers), and each file's path, size and modification time,
// whatever order the files are listed in. A repeated start after a lost answer or an
// interruption then continues the same upload instead of creating a second
// scene or version, while a file edited in place, even to the same size,
// gives a new key and a new upload.
func IdempotencyKey(req gateway.StartRequest, files []LocalFile) string {
	keyed := make([]keyedFile, len(files))
	for i, f := range files {
		keyed[i] = keyedFile{Path: f.Path, Size: f.Size, ModTime: f.ModTime.UnixNano()}
	}
	sort.Slice(keyed, func(i, j int) bool { return keyed[i].Path < keyed[j].Path })
	content, err := json.Marshal(struct {
		Target     gateway.Target `json:"target"`
		SceneName  string         `json:"sceneName"`
		Scale      float64        `json:"scale"`
		SDKVersion string         `json:"sdkVersion"`
		Files      []keyedFile    `json:"files"`
	}{req.Target, req.SceneName, req.Scale, req.SDKVersion, keyed})
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(content)
	return "cli-" + hex.EncodeToString(sum[:16])
}

// CompletedError reports a start the gateway answered with an upload it
// had already completed: the key matched an earlier run, so this run's
// files would go nowhere.
type CompletedError struct {
	UploadID string
	SceneID  string
	Version  int
}

func (e *CompletedError) Error() string {
	return fmt.Sprintf("the gateway already completed upload %s of scene %s version %d with these files; nothing was sent", e.UploadID, e.SceneID, e.Version)
}

// Start posts the file list, repeating the request while the gateway asks
// for that (409 START_IN_PROGRESS, 503 UNAVAILABLE, 429, a network error)
// when an idempotency key makes the repeat safe. A batched answer that is
// already completed is a *CompletedError.
func Start(ctx context.Context, client *gateway.Client, req gateway.StartRequest, key string, log *ui.Logger) (gateway.StartAnswer, error) {
	for attempt := 1; ; attempt++ {
		answer, err := client.StartUpload(ctx, req, key)
		if err == nil && answer.Flow == gateway.FlowBatched && answer.Completed {
			return answer, &CompletedError{UploadID: answer.UploadID, SceneID: answer.SceneID, Version: answer.Version}
		}
		if err == nil || key == "" || attempt == maxAttempts || !gateway.IsRetryableBatchError(err) {
			return answer, err
		}
		delay := client.RetryDelay(attempt, err)
		log.Debug("POST /uploads failed (%v), retrying in %v", err, delay)
		if err := client.Sleep(ctx, delay); err != nil {
			return gateway.StartAnswer{}, err
		}
	}
}

// IncompleteError reports that every batch was sent but the gateway still
// lists files as missing.
type IncompleteError struct {
	UploadID  string
	Remaining int
	Missing   []string
}

func (e *IncompleteError) Error() string {
	named := e.Missing
	if len(named) > maxMissingNamed {
		named = append(named[:maxMissingNamed:maxMissingNamed], "...")
	}
	if len(named) == 0 {
		return fmt.Sprintf("upload %s is not complete: the gateway still lists %d files as missing", e.UploadID, e.Remaining)
	}
	return fmt.Sprintf("upload %s is not complete: the gateway still lists %d files as missing (%s)", e.UploadID, e.Remaining, strings.Join(named, ", "))
}

// FinishingError is an upload whose every file is stored, but which the
// gateway was still finishing when the CLI stopped asking.
type FinishingError struct {
	UploadID string
	Waited   time.Duration
}

func (e *FinishingError) Error() string {
	return fmt.Sprintf("upload %s is stored but the gateway was still finishing it after %s", e.UploadID, e.Waited)
}

// BatchError is a batch that failed for good; UploadID names the upload so
// the user can report it.
type BatchError struct {
	UploadID string
	Batch    int
	Cause    error
}

func (e *BatchError) Error() string {
	return fmt.Sprintf("batch %d of upload %s failed: %v", e.Batch, e.UploadID, e.Cause)
}

func (e *BatchError) Unwrap() error { return e.Cause }

// SendBatches sends every batch to path with at most parallel in flight,
// retrying a batch the gateway could not take for the moment. It returns the
// answer of the batch that completed the upload. A batch the gateway refuses
// (a 4xx) stops the upload: the batches in flight are cut short, no new one
// starts.
func SendBatches(ctx context.Context, client *gateway.Client, uploadID, path string, query url.Values, batches [][]LocalFile, parallel int, log *ui.Logger, progress *ui.Progress) (gateway.BatchAnswer, error) {
	if log == nil {
		log = ui.New(io.Discard, ui.Options{})
	}
	if parallel < 1 {
		parallel = 1
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var mu sync.Mutex
	var firstErr error
	var last gateway.BatchAnswer
	var completed bool
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
		cancel()
	}

	// stop ends dispatch without cutting the batches in flight short
	stop := make(chan struct{})
	var stopOnce sync.Once
	indices := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < parallel; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indices {
				answer, err := sendBatch(ctx, client, path, query, batches[i], progress, log, i+1)
				var finishing *FinishingError
				if errors.As(err, &finishing) {
					// every file is stored; another batch may be the one
					// finishing the upload, so nothing is cancelled
					mu.Lock()
					if firstErr == nil {
						firstErr = &BatchError{UploadID: uploadID, Batch: i + 1, Cause: err}
					}
					mu.Unlock()
					stopOnce.Do(func() { close(stop) })
					return
				}
				if err != nil {
					fail(&BatchError{UploadID: uploadID, Batch: i + 1, Cause: err})
					return
				}
				mu.Lock()
				if answer.Completed {
					completed = true
				}
				if answer.Completed || !completed {
					last = answer
				}
				mu.Unlock()
			}
		}()
	}
dispatch:
	for i := range batches {
		select {
		case indices <- i:
		case <-stop:
			break dispatch
		case <-ctx.Done():
			break dispatch
		}
	}
	close(indices)
	wg.Wait()
	// a completed answer settles it: whatever another batch met afterwards,
	// every file is stored and the upload is finished
	if completed {
		return last, nil
	}
	if firstErr != nil {
		return gateway.BatchAnswer{}, firstErr
	}
	if err := ctx.Err(); err != nil {
		return gateway.BatchAnswer{}, err
	}
	return last, &IncompleteError{UploadID: uploadID, Remaining: last.Remaining, Missing: last.Missing}
}

func sendBatch(ctx context.Context, client *gateway.Client, path string, query url.Values, batch []LocalFile, progress *ui.Progress, log *ui.Logger, number int) (gateway.BatchAnswer, error) {
	parts := make([]gateway.Part, 0, len(batch))
	var bytes int64
	for _, f := range batch {
		parts = append(parts, partOf(f))
		bytes += f.Size
	}
	var waited time.Duration
	for attempt, asked := 1, 0; ; {
		// a resent batch is not counted again
		if attempt > 1 || asked > 0 {
			progress = nil
		}
		answer, err := client.PutBatch(ctx, path, query, parts, progress)
		if err == nil {
			switch {
			case answer.Completed:
				// stored may be 0: the gateway finished the upload before this
				// request reached it (a lost answer, or a resumed upload)
				log.Debug("batch %d: %d files; upload %s is complete", number, len(batch), answer.UploadID)
				return answer, nil
			case answer.Finishing:
				// another request is finishing the upload; every file is
				// stored, so this has its own, longer budget
				asked++
				if asked == finishAttempts {
					return gateway.BatchAnswer{}, &FinishingError{UploadID: answer.UploadID, Waited: waited}
				}
				log.Debug("batch %d: the gateway is finishing the upload; asking again in %v", number, finishDelay)
				if err := client.Sleep(ctx, finishDelay); err != nil {
					return gateway.BatchAnswer{}, err
				}
				waited += finishDelay
				continue
			case answer.Stored == 0 && len(batch) > 0:
				return gateway.BatchAnswer{}, fmt.Errorf("the gateway stored none of the %d files of batch %d", len(batch), number)
			default:
				log.Debug("batch %d: %d files, %d bytes stored; %d remaining", number, len(batch), bytes, answer.Remaining)
				return answer, nil
			}
		}
		if attempt == maxAttempts || ctx.Err() != nil || !gateway.IsRetryableBatchError(err) {
			return gateway.BatchAnswer{}, err
		}
		delay := client.RetryDelay(attempt, err)
		var gerr *gateway.Error
		if errors.As(err, &gerr) && gerr.Code == "FINISH_FAILED" {
			log.Warn("The gateway stored batch %d but could not finish the upload; sending it again in %v", number, delay)
		} else {
			log.Debug("batch %d failed (%v), retrying in %v", number, err, delay)
		}
		if err := client.Sleep(ctx, delay); err != nil {
			return gateway.BatchAnswer{}, err
		}
		attempt++
	}
}
