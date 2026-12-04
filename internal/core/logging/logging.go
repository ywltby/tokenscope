// Package logging provides TokenScope's non-blocking daily file log and
// reports a non-fatal diagnostic when file logging is unavailable.
package logging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Status describes the initialization outcome for startup diagnostics.
type Status struct {
	State   string  `json:"state"`
	Dir     *string `json:"dir"`
	Message *string `json:"message"`
}

// Options injects the clock and process services. Unspecified fields use
// time.Now, os.Stderr, and os.Getenv.
type Options struct {
	Now       func() time.Time
	Stderr    io.Writer
	LookupEnv func(string) string
	// CheckFile may reject an individual log target before it is opened or created.
	CheckFile func(string) error
}

// Logging holds the logger and its lifetime guard. Call Close on shutdown
// to drain pending records. Neither initialization nor Close sets slog's
// global default logger.
type Logging struct {
	Status Status
	Logger *slog.Logger
	out    *dailyOutput
}

// Close drains and closes the file writer. It does not close stderr.
func (l *Logging) Close() error {
	if l.out == nil {
		return nil
	}
	return l.out.close()
}

// Initializer allows one logging registration in a process. Repeated
// initialization reports off without replacing the existing writer.
type Initializer struct {
	mu         sync.Mutex
	registered bool
}

var processLogger Initializer

// InitIn initializes logging after the caller has chosen its own data root.
func InitIn(component, base string, opts Options) *Logging {
	return processLogger.InitIn(component, base, opts)
}

// InitIn initializes this owner's log or returns a usable stderr fallback.
// It does not discover or touch the process's real user profile.
func (i *Initializer) InitIn(component, base string, opts Options) *Logging {
	i.mu.Lock()
	defer i.mu.Unlock()

	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.LookupEnv == nil {
		opts.LookupEnv = os.Getenv
	}
	levels := parseLevels(opts.LookupEnv("RUST_LOG"))
	if i.registered {
		msg := "全局日志 subscriber 已存在（重复初始化），本次输出关闭"
		return &Logging{Status: Status{State: "off", Message: &msg}, Logger: newLogger(io.Discard, opts.Now, levels)}
	}
	i.registered = true

	if base == "" {
		return stderrFallback("无法定位数据目录，文件日志不可用", opts, levels)
	}
	dir := filepath.Join(base, "logs")
	date := utcDay(opts.Now())
	if opts.CheckFile != nil {
		if err := opts.CheckFile(dailyLogPath(dir, date)); err != nil {
			return stderrFallback(fmt.Sprintf("日志文件路径不可用: %v", err), opts, levels)
		}
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return stderrFallback(fmt.Sprintf("日志目录创建失败: %s（%v）", dir, err), opts, levels)
	}
	file, err := openDailyLog(dir, date, opts.CheckFile)
	if err != nil {
		return stderrFallback(fmt.Sprintf("文件日志不可用: %s（%v）", dir, err), opts, levels)
	}
	out := &dailyOutput{queue: make(chan []byte, 128_000), done: make(chan struct{})}
	go out.run(dir, date, file, opts)
	log := &Logging{Status: Status{State: "ok", Dir: &dir}, Logger: newLogger(out, opts.Now, levels), out: out}
	log.Logger.Info(fmt.Sprintf("日志系统初始化完成（%s），目录: %s", component, dir))
	return log
}

func stderrFallback(reason string, opts Options, levels levelsFilter) *Logging {
	if _, err := fmt.Fprintf(opts.Stderr, "TokenScope 日志降级: %s\n", reason); err != nil {
		msg := fmt.Sprintf("%s（stderr 亦不可用：%v）", reason, err)
		return &Logging{Status: Status{State: "off", Message: &msg}, Logger: newLogger(io.Discard, opts.Now, levels)}
	}
	log := &Logging{Status: Status{State: "stderr", Message: &reason}, Logger: newLogger(opts.Stderr, opts.Now, levels)}
	log.Logger.Warn(reason + "（已退回 stderr 输出）")
	return log
}

func utcDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

func dailyLogPath(dir, date string) string { return filepath.Join(dir, "tokenscope.log."+date) }

func openDailyLog(dir, date string, check func(string) error) (*os.File, error) {
	path := dailyLogPath(dir, date)
	if check != nil {
		if err := check(path); err != nil {
			return nil, err
		}
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
}

type dailyOutput struct {
	mu     sync.Mutex
	closed bool
	queue  chan []byte
	done   chan struct{}
	err    error // worker-owned, read only after done closes
}

func (o *dailyOutput) Write(data []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return 0, io.ErrClosedPipe
	}
	// Preserve the v0.11.0 non-blocking, lossy behavior under saturation.
	// slog reuses its format buffer, so the worker must own its queued copy.
	if len(o.queue) < cap(o.queue) {
		o.queue <- bytes.Clone(data)
	}
	return len(data), nil
}

func (o *dailyOutput) close() error {
	o.mu.Lock()
	if !o.closed {
		o.closed = true
		close(o.queue)
	}
	o.mu.Unlock()
	<-o.done
	return o.err
}

func (o *dailyOutput) run(dir, date string, file *os.File, opts Options) {
	defer close(o.done)
	for record := range o.queue {
		if next := utcDay(opts.Now()); next > date {
			// If rotation cannot open the new file, keep the current one
			// and report the failure to stderr without recursing through
			// the logger. The next UTC day can try to rotate again.
			date = next
			rotated, err := openDailyLog(dir, date, opts.CheckFile)
			if err != nil {
				fmt.Fprintf(opts.Stderr, "TokenScope 日志滚动失败: %v\n", err)
			} else {
				if err := file.Close(); err != nil {
					fmt.Fprintf(opts.Stderr, "TokenScope 关闭旧日志失败: %v\n", err)
				}
				file = rotated
			}
		}
		if _, err := file.Write(record); err != nil && o.err == nil {
			o.err = err
			fmt.Fprintf(opts.Stderr, "TokenScope 日志写入失败: %v\n", err)
		}
	}
	o.err = errors.Join(o.err, file.Sync(), file.Close())
}

func newLogger(out io.Writer, now func() time.Time, levels levelsFilter) *slog.Logger {
	text := slog.NewTextHandler(out, &slog.HandlerOptions{
		Level:     traceLevel,
		AddSource: true,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.SourceKey {
				if source, ok := a.Value.Any().(*slog.Source); ok && source != nil {
					return slog.String(slog.SourceKey, fmt.Sprintf("%s:%d", legacyTarget(source.Function), source.Line))
				}
			}
			if a.Key == slog.LevelKey && a.Value.Any() == traceLevel {
				return slog.String(slog.LevelKey, "TRACE")
			}
			return a
		},
	})
	return slog.New(levelHandler{h: text, now: now, levels: levels})
}

type levelHandler struct {
	h      slog.Handler
	now    func() time.Time
	levels levelsFilter
}

func (h levelHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.levels.minimum
}

func (h levelHandler) Handle(ctx context.Context, r slog.Record) error {
	fn, _ := runtime.CallersFrames([]uintptr{r.PC}).Next()
	if r.Level < h.levels.forTarget(legacyTarget(fn.Function)) {
		return nil
	}
	r.Time = h.now().UTC()
	return h.h.Handle(ctx, r)
}

func (h levelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.h = h.h.WithAttrs(attrs)
	return h
}

func (h levelHandler) WithGroup(name string) slog.Handler {
	h.h = h.h.WithGroup(name)
	return h
}

func legacyTarget(function string) string {
	// Go stores a package path, then a dot and the function/receiver. Keep
	// the tokenscope::package shape users already use with RUST_LOG.
	if j := strings.LastIndexByte(function, '/'); j >= 0 {
		function = function[j+1:]
	}
	pkg, _, _ := strings.Cut(function, ".")
	if pkg == "" {
		return "tokenscope"
	}
	return "tokenscope::" + pkg
}

const (
	traceLevel slog.Level = -8
	offLevel   slog.Level = 127
)

type levelsFilter struct {
	global, minimum slog.Level
	targets         map[string]slog.Level
}

func parseLevels(raw string) levelsFilter {
	defaults := levelsFilter{global: slog.LevelInfo, minimum: slog.LevelInfo}
	if strings.TrimSpace(raw) == "" {
		return defaults
	}
	levels := levelsFilter{global: offLevel, minimum: offLevel}
	for item := range strings.SplitSeq(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if level, ok := readLevel(item); ok {
			levels.global = level
			continue
		}
		target, value, assigned := strings.Cut(item, "=")
		if target == "" || strings.ContainsAny(target, " \t\r\n") {
			return defaults
		}
		level := traceLevel
		if assigned {
			var ok bool
			level, ok = readLevel(value)
			if !ok {
				return defaults
			}
		}
		if levels.targets == nil {
			levels.targets = make(map[string]slog.Level)
		}
		levels.targets[target] = level
	}
	if levels.global == offLevel && len(levels.targets) == 0 && !strings.EqualFold(strings.TrimSpace(raw), "off") {
		return defaults
	}
	levels.minimum = levels.global
	for _, level := range levels.targets {
		levels.minimum = min(levels.minimum, level)
	}
	return levels
}

func readLevel(raw string) (slog.Level, bool) {
	switch strings.ToLower(raw) {
	case "trace":
		return traceLevel, true
	case "debug":
		return slog.LevelDebug, true
	case "info":
		return slog.LevelInfo, true
	case "warn":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	case "off":
		return offLevel, true
	default:
		return 0, false
	}
}

func (levels levelsFilter) forTarget(target string) slog.Level {
	level := levels.global
	longest := 0
	for prefix, candidate := range levels.targets {
		if len(prefix) > longest && strings.HasPrefix(target, prefix) {
			level, longest = candidate, len(prefix)
		}
	}
	return level
}
