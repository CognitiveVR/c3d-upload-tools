// Package gateway is the HTTP client for the Cognitive3D upload gateway.
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cognitivevr/c3d-upload-tools/v2/internal/ui"
	"github.com/cognitivevr/c3d-upload-tools/v2/internal/version"
)

const (
	defaultResponseHeaderTimeout = 60 * time.Second
	dialTimeout                  = 30 * time.Second
	tlsHandshakeTimeout          = 30 * time.Second
	debugBodyLimitBytes          = 4096
)

// Part is one multipart part. Open is called once per request and may return
// an in-memory reader. The reader may be closed while a Read on it is in
// flight, so it must tolerate that, as *os.File and in-memory readers do.
type Part struct {
	Field       string
	Filename    string
	ContentType string
	Size        int64
	Open        func() (io.ReadCloser, error)
}

type Response struct {
	StatusCode  int
	Body        []byte
	ContentType string

	header http.Header
}

// User is the body of GET /user. KeyExpiresAtMilliseconds is epoch
// milliseconds, 0 for a key that never expires.
type User struct {
	ProjectName              string `json:"projectName"`
	OrganizationName         string `json:"organizationName"`
	KeyExpiresAtMilliseconds int64  `json:"keyExpiresAt"`
}

// Client is safe for concurrent use.
type Client struct {
	baseURL   string
	host      string
	apiKey    string
	userAgent string
	log       *ui.Logger

	preflighted atomic.Bool

	apiHTTP    *http.Client
	uploadHTTP *http.Client

	sleep  func(ctx context.Context, d time.Duration) error
	random func() float64
}

// UserAgent is the User-Agent this binary sends.
func UserAgent() string {
	return fmt.Sprintf("%s/%s (%s/%s)", binaryName, version.Version, runtime.GOOS, runtime.GOARCH)
}

type options struct {
	responseHeaderTimeout time.Duration
	sleep                 func(ctx context.Context, d time.Duration) error
}

type Option func(*options)

// WithResponseHeaderTimeout bounds the wait for response headers on every
// request except PostMultipart; the default is 60 seconds.
func WithResponseHeaderTimeout(d time.Duration) Option {
	return func(o *options) { o.responseHeaderTimeout = d }
}

// WithSleep replaces the wait between retries, for tests.
func WithSleep(sleep func(ctx context.Context, d time.Duration) error) Option {
	return func(o *options) { o.sleep = sleep }
}

// New returns a client for baseURL, which includes the /v0 prefix. A nil log
// discards debug output.
func New(baseURL, apiKey, userAgent string, log *ui.Logger, opts ...Option) *Client {
	o := options{responseHeaderTimeout: defaultResponseHeaderTimeout, sleep: sleepContext}
	for _, opt := range opts {
		opt(&o)
	}
	if log == nil {
		log = ui.New(io.Discard, ui.Options{})
	}
	host := baseURL
	if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
		host = u.Host
	}
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		host:       host,
		apiKey:     apiKey,
		userAgent:  userAgent,
		log:        log,
		apiHTTP:    newHTTPClient(o.responseHeaderTimeout),
		uploadHTTP: newHTTPClient(0),
		sleep:      o.sleep,
		random:     jitterFraction,
	}
}

// MarkPreflighted records that the key was verified, so a later 401 with an
// empty body on a scene-scoped route means the scene is not accessible.
func (c *Client) MarkPreflighted() { c.preflighted.Store(true) }

func (c *Client) VerifyKey(ctx context.Context) error {
	return c.Get(ctx, "/apiKeys/verify", nil, nil)
}

func (c *Client) User(ctx context.Context) (User, error) {
	var u User
	err := c.Get(ctx, "/user", nil, &u)
	return u, err
}

// Get retries 429, a 5xx other than 501 and 505, and transport errors; out
// may be nil.
func (c *Client) Get(ctx context.Context, path string, query url.Values, out any) error {
	resp, err := c.withRetry(ctx, path, func() (*Response, error) {
		return c.attempt(ctx, c.apiHTTP, http.MethodGet, path, query, nil, 0, "", nil)
	})
	if err != nil {
		return err
	}
	return c.decode(http.MethodGet, path, resp, out)
}

func (c *Client) Delete(ctx context.Context, path string, query url.Values, out any) error {
	resp, err := c.attempt(ctx, c.apiHTTP, http.MethodDelete, path, query, nil, 0, "", nil)
	if err != nil {
		return err
	}
	return c.decode(http.MethodDelete, path, resp, out)
}

func (c *Client) PostJSON(ctx context.Context, path string, query url.Values, body any) (*Response, error) {
	return c.postJSON(ctx, path, query, body, nil)
}

func (c *Client) postJSON(ctx context.Context, path string, query url.Values, body any, extra http.Header) (*Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode POST %s body: %w", path, err)
	}
	reader := &sentReader{r: bytes.NewReader(data), remaining: int64(len(data))}
	resp, err := c.attempt(ctx, c.apiHTTP, http.MethodPost, path, query, reader, int64(len(data)), "application/json", extra)
	return c.result(http.MethodPost, path, resp, err, reader.sent.Load())
}

// PostMultipart has no response-header timeout: the gateway answers only
// after it has processed every part. A part that cannot be opened or read, or
// whose size differs from Part.Size, fails with Kind LocalFile whatever the
// transport reports. progress counts every body byte, headers included, and
// its total is set to the body length.
func (c *Client) PostMultipart(ctx context.Context, path string, query url.Values, parts []Part, progress *ui.Progress) (*Response, error) {
	return c.multipart(ctx, http.MethodPost, path, query, parts, progress, true)
}

// multipart sends parts; with setTotal the progress total becomes this
// body's length, else the caller's total stands (one bar over many batches).
func (c *Client) multipart(ctx context.Context, method, path string, query url.Values, parts []Part, progress *ui.Progress, setTotal bool) (*Response, error) {
	body, contentType, contentLength, err := NewMultipartBody(parts, multipart.NewWriter(io.Discard).Boundary())
	if err != nil {
		return nil, fmt.Errorf("build %s %s body: %w", method, path, err)
	}
	var reader io.ReadCloser = body
	if progress != nil {
		if setTotal {
			progress.SetTotal(contentLength)
		}
		reader = struct {
			io.Reader
			io.Closer
		}{ui.CountingReader(body, progress), body}
	}
	resp, err := c.attempt(ctx, c.uploadHTTP, method, path, query, reader, contentLength, contentType, nil)
	_ = body.Close()
	if local := body.failure(); local != nil {
		return nil, newLocalFileError(method, path, local)
	}
	return c.result(method, path, resp, err, body.BodySent())
}

func (c *Client) result(method, path string, resp *Response, err error, bodySent bool) (*Response, error) {
	if err == nil {
		err = c.statusError(method, path, resp)
	}
	if err != nil {
		var gerr *Error
		if errors.As(err, &gerr) {
			gerr.BodySent = bodySent
		}
		return nil, err
	}
	return resp, nil
}

func (c *Client) decode(method, path string, resp *Response, out any) error {
	if err := c.statusError(method, path, resp); err != nil {
		return err
	}
	if out == nil || len(bytes.TrimSpace(resp.Body)) == 0 {
		return nil
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return fmt.Errorf("decode %s %s response: %w", method, path, err)
	}
	return nil
}

func (c *Client) statusError(method, path string, resp *Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	shown := resp.Body
	if len(shown) > debugBodyLimitBytes {
		shown = shown[:debugBodyLimitBytes]
	}
	c.log.Debug("%s %s returned status %d: %s", method, path, resp.StatusCode, shown)
	gerr := newStatusError(method, path, resp.StatusCode, resp.Body, resp.ContentType, c.preflighted.Load())
	gerr.RetryAfter = resp.header.Get("Retry-After")
	return gerr
}

// attempt sends one request and reads the whole response, whatever its
// status. Transport and read failures come back as *Error. contentLength -1
// means unknown (chunked).
func (c *Client) attempt(ctx context.Context, hc *http.Client, method, path string, query url.Values, body io.Reader, contentLength int64, contentType string, extra http.Header) (*Response, error) {
	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, fmt.Errorf("build %s %s request: %w", method, path, err)
	}
	if body != nil {
		req.ContentLength = contentLength
	}
	req.Header.Set("Authorization", "APIKEY:DEVELOPER "+c.apiKey)
	req.Header.Set("User-Agent", c.userAgent)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if method == http.MethodGet || method == http.MethodDelete {
		req.Header.Set("Accept", "application/json")
	}
	for name, values := range extra {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	c.log.Debug("%s %s", method, path)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, c.transportError(ctx, method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, c.transportError(ctx, method, path, err)
	}
	return &Response{StatusCode: resp.StatusCode, Body: data, ContentType: resp.Header.Get("Content-Type"), header: resp.Header}, nil
}

func (c *Client) transportError(ctx context.Context, method, path string, err error) *Error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		err = uerr.Err
	}
	return newTransportError(method, path, c.host, err, false, ctx.Err() != nil)
}

// newHTTPClient has no overall timeout; a zero responseHeaderTimeout waits
// for headers indefinitely. Redirects are returned, not followed.
func newHTTPClient(responseHeaderTimeout time.Duration) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = http.ProxyFromEnvironment
	t.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = tlsHandshakeTimeout
	t.ResponseHeaderTimeout = responseHeaderTimeout
	return &http.Client{
		Transport:     t,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// sentReader reports whether every byte of a body of known size was read.
type sentReader struct {
	r         io.Reader
	remaining int64
	sent      atomic.Bool
}

func (s *sentReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.remaining -= int64(n)
	if s.remaining <= 0 {
		s.sent.Store(true)
	}
	return n, err
}

// jitterFraction returns a uniform value in [0, 1) from the system's random
// source; a read failure yields the midpoint so a retry still waits.
func jitterFraction() float64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0.5
	}
	return float64(binary.LittleEndian.Uint64(b[:])>>11) / (1 << 53)
}
