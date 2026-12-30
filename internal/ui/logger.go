// Package ui writes human diagnostics and progress to stderr.
package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const timestampLayout = "2006-01-02 15:04:05"

// Options selects the logger's output format and verbosity.
type Options struct {
	JSON    bool
	Verbose bool
	Quiet   bool
	Color   bool
}

type level int

const (
	levelInfo level = iota
	levelWarn
	levelError
	levelDebug
)

var levelTags = [...]string{"INFO", "WARN", "ERROR", "DEBUG"}
var levelNames = [...]string{"info", "warn", "error", "debug"}
var levelColors = [...]string{"32", "33", "31", "36"}

// Logger is safe for concurrent use.
type Logger struct {
	mu    sync.Mutex
	w     io.Writer
	opts  Options
	color bool
	now   func() time.Time
}

// New returns a Logger writing to w.
func New(w io.Writer, opts Options) *Logger {
	return &Logger{w: w, opts: opts, color: shouldColor(opts, w), now: time.Now}
}

func shouldColor(opts Options, w io.Writer) bool {
	if !opts.Color || opts.JSON || os.Getenv("NO_COLOR") != "" {
		return false
	}
	f, ok := w.(*os.File)
	return ok && IsTerminal(f)
}

func (l *Logger) Info(format string, args ...any)  { l.log(levelInfo, format, args) }
func (l *Logger) Warn(format string, args ...any)  { l.log(levelWarn, format, args) }
func (l *Logger) Error(format string, args ...any) { l.log(levelError, format, args) }
func (l *Logger) Debug(format string, args ...any) { l.log(levelDebug, format, args) }

func (l *Logger) log(lv level, format string, args []any) {
	if lv == levelDebug && !l.opts.Verbose {
		return
	}
	if l.opts.Quiet && (lv == levelInfo || lv == levelDebug) {
		return
	}
	l.emit(lv, fmt.Sprintf(format, args...), nil)
}

type jsonRecord struct {
	Level           string        `json:"level"`
	Message         string        `json:"message"`
	Error           string        `json:"error,omitempty"`
	Hint            string        `json:"hint,omitempty"`
	StatusCode      int           `json:"status_code,omitempty"`
	Code            string        `json:"code,omitempty"`
	Errors          []ErrorDetail `json:"errors,omitempty"`
	ErrorsTruncated bool          `json:"errors_truncated,omitempty"`
}

// ErrorDetail is one problem the gateway named, with the file it is about.
type ErrorDetail struct {
	Code    string `json:"code"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
}

// ErrorFields is everything an error record may carry: Error is the CLI's
// kind, Code the gateway's own code, Errors its per-file findings.
type ErrorFields struct {
	Error           string
	Message         string
	Hint            string
	StatusCode      int
	Code            string
	Errors          []ErrorDetail
	ErrorsTruncated bool
}

// ErrorRecord logs an error with a machine-readable code, an optional hint and
// an optional HTTP status code (zero means none).
func (l *Logger) ErrorRecord(code, message, hint string, statusCode int) {
	l.ErrorRecordFields(ErrorFields{Error: code, Message: message, Hint: hint, StatusCode: statusCode})
}

// ErrorRecordFields is ErrorRecord with the gateway's code and findings.
func (l *Logger) ErrorRecordFields(f ErrorFields) {
	text := f.Message
	if f.Hint != "" {
		text = fmt.Sprintf("%s (hint: %s)", f.Message, f.Hint)
	}
	l.emit(levelError, text, &jsonRecord{
		Error: f.Error, Message: f.Message, Hint: f.Hint, StatusCode: f.StatusCode,
		Code: f.Code, Errors: f.Errors, ErrorsTruncated: f.ErrorsTruncated,
	})
}

func (l *Logger) emit(lv level, text string, rec *jsonRecord) {
	var line []byte
	if l.opts.JSON {
		if rec == nil {
			rec = &jsonRecord{Message: text}
		}
		rec.Level = levelNames[lv]
		line, _ = json.Marshal(rec)
		line = append(line, '\n')
	} else {
		tag := "[" + levelTags[lv] + "]"
		if l.color {
			tag = "[\x1b[" + levelColors[lv] + "m" + levelTags[lv] + "\x1b[0m]"
		}
		line = []byte("[" + l.now().Format(timestampLayout) + "] " + tag + " " + printableLines(text) + "\n")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.w.Write(line)
}

// printableLines applies Printable to each line, keeping the newlines that
// separate them.
func printableLines(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = Printable(line)
	}
	return strings.Join(lines, "\n")
}
