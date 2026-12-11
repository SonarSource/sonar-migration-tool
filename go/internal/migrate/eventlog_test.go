// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/redact"
)

// newTestLogger wires the teeing eventHandler around a TextHandler whose
// output lands in buf, capturing INFO+ records into c. Returns the logger so
// tests can exercise the real production wiring from RunMigrate.
func newTestLogger(buf *bytes.Buffer, c *eventCollector, level slog.Level) *slog.Logger {
	base := slog.NewTextHandler(buf, &slog.HandlerOptions{Level: level})
	return slog.New(newEventHandler(base, c))
}

// newEventLogger creates a logger + buffer + collector wired at LevelInfo — the
// common setup shared by all eventlog tests.
func newEventLogger(t *testing.T) (*slog.Logger, *bytes.Buffer, *eventCollector) {
	t.Helper()
	var buf bytes.Buffer
	c := &eventCollector{}
	return newTestLogger(&buf, c, slog.LevelInfo), &buf, c
}

// TestEventHandler_Passthrough asserts that an Info log is both forwarded to
// the inner TextHandler (visible in the buffer) AND captured exactly once by
// the collector.
func TestEventHandler_Passthrough(t *testing.T) {
	logger, buf, c := newEventLogger(t)

	logger.Info("hello world", "k", "v")

	// Passthrough: the inner TextHandler must have emitted the line.
	out := buf.String()
	if !strings.Contains(out, "hello world") {
		t.Errorf("inner handler output missing message: %q", out)
	}
	if !strings.Contains(out, "k=v") {
		t.Errorf("inner handler output missing attr: %q", out)
	}

	// Capture: exactly one LogEvent collected.
	events := c.snapshot()
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 captured event, got %d: %+v", len(events), events)
	}
	e := events[0]
	if e.Message != "hello world" {
		t.Errorf("message: got %q, want %q", e.Message, "hello world")
	}
	if e.Level != slog.LevelInfo.String() {
		t.Errorf("level: got %q, want %q", e.Level, slog.LevelInfo.String())
	}
	if got := e.Attrs["k"]; got != "v" {
		t.Errorf("attr k: got %v, want %q", got, "v")
	}
}

// TestEventHandler_ErrorAttrKeepsMessage asserts that an error attr reaches
// run_events.jsonl as its message. Stored as the raw error value it encoded
// as {}, which hid why a project's main branch failed to import.
func TestEventHandler_ErrorAttrKeepsMessage(t *testing.T) {
	logger, _, c := newEventLogger(t)

	logger.Warn("main branch not imported", "err", errors.New("CE task FAILED: boom"))

	events := c.snapshot()
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 captured event, got %d: %+v", len(events), events)
	}
	if got := events[0].Attrs["err"]; got != "CE task FAILED: boom" {
		t.Errorf("err attr: got %#v, want the error message", got)
	}
	line, err := json.Marshal(events[0])
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	if !strings.Contains(string(line), `"err":"CE task FAILED: boom"`) {
		t.Errorf("encoded event lost the error message: %s", line)
	}
}

// TestEventHandler_LevelFilterParity asserts that at LevelInfo a Debug record
// is captured by neither the inner handler nor the collector — the teeing
// handler delegates Enabled() to the inner handler, so the filter is shared.
func TestEventHandler_LevelFilterParity(t *testing.T) {
	logger, buf, c := newEventLogger(t)

	logger.Debug("this should be dropped", "k", "v")

	if out := buf.String(); strings.Contains(out, "this should be dropped") {
		t.Errorf("inner handler captured a Debug record at LevelInfo: %q", out)
	}
	if events := c.snapshot(); len(events) != 0 {
		t.Errorf("collector captured a Debug record at LevelInfo: %+v", events)
	}

	// Sanity: an Info record at the same level is captured by both.
	logger.Info("kept")
	if out := buf.String(); !strings.Contains(out, "kept") {
		t.Errorf("inner handler dropped an Info record at LevelInfo: %q", out)
	}
	if events := c.snapshot(); len(events) != 1 {
		t.Errorf("collector should hold exactly the 1 Info record, got %+v", events)
	}
}

// TestEventHandler_Concurrency launches 200 goroutines that each log 50 unique
// messages through the same logger. After the WaitGroup join the collector
// must hold exactly 200*50 events, with the full expected set present and no
// torn data. Run under `go test -race` to catch data races on the collector.
func TestEventHandler_Concurrency(t *testing.T) {
	const (
		goroutines    = 200
		perGoroutine  = 50
		expectedTotal = goroutines * perGoroutine
	)

	logger, _, c := newEventLogger(t)

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				logger.Info("concurrent", "g", g, "i", i)
			}
		}(g)
	}
	wg.Wait()

	events := c.snapshot()
	if len(events) != expectedTotal {
		t.Fatalf("event count: got %d, want %d (drops or duplicates)", len(events), expectedTotal)
	}

	// Build the full expected set of (g,i) pairs and verify exact coverage
	// with no torn attr data.
	seen := make(map[string]int, expectedTotal)
	for _, e := range events {
		if e.Message != "concurrent" {
			t.Fatalf("torn message: got %q, want %q", e.Message, "concurrent")
		}
		// Numeric attrs are stored as their original int64 here (the JSON
		// float64 conversion only happens on decode), so format them
		// directly into a stable key.
		key := fmt.Sprintf("%v:%v", e.Attrs["g"], e.Attrs["i"])
		seen[key]++
	}
	if len(seen) != expectedTotal {
		t.Fatalf("unique (g,i) pairs: got %d, want %d", len(seen), expectedTotal)
	}
	for g := 0; g < goroutines; g++ {
		for i := 0; i < perGoroutine; i++ {
			key := fmt.Sprintf("%d:%d", g, i)
			switch n := seen[key]; {
			case n == 0:
				t.Fatalf("missing event for (g=%d,i=%d)", g, i)
			case n > 1:
				t.Fatalf("duplicate event for (g=%d,i=%d): seen %d times", g, i, n)
			}
		}
	}
}

// TestEventHandler_WithAttrsTees asserts that a derived logger (via With /
// WithAttrs) still tees into the same collector and that the bound attrs
// appear on the captured events.
func TestEventHandler_WithAttrsTees(t *testing.T) {
	logger, buf, c := newEventLogger(t)

	derived := logger.With("k", "v")
	derived.Info("derived message", "extra", "payload")

	// Inner handler still gets the bound + per-call attrs.
	out := buf.String()
	if !strings.Contains(out, "k=v") {
		t.Errorf("inner handler missing bound attr k=v: %q", out)
	}
	if !strings.Contains(out, "extra=payload") {
		t.Errorf("inner handler missing per-call attr: %q", out)
	}

	events := c.snapshot()
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 captured event, got %d: %+v", len(events), events)
	}
	e := events[0]
	if e.Message != "derived message" {
		t.Errorf("message: got %q, want %q", e.Message, "derived message")
	}
	if got := e.Attrs["k"]; got != "v" {
		t.Errorf("bound attr k: got %v, want %q", got, "v")
	}
	if got := e.Attrs["extra"]; got != "payload" {
		t.Errorf("per-call attr extra: got %v, want %q", got, "payload")
	}

	// A logger with a WithGroup still tees, and per-call attrs land under the
	// dotted group path on the captured event (matching prefixGroups). Using a
	// per-call attr (rather than a chained With) keeps the assertion on the
	// single, unambiguous group prefix that flattenAttr applies at Handle time.
	grouped := logger.WithGroup("grp")
	grouped.Info("grouped message", "nested", "x")
	events = c.snapshot()
	if len(events) != 2 {
		t.Fatalf("expected 2 captured events after group log, got %d", len(events))
	}
	last := events[1]
	if got := last.Attrs["grp.nested"]; got != "x" {
		t.Errorf("grouped attr grp.nested: got %v, want %q (attrs=%+v)", got, "x", last.Attrs)
	}
}

// TestEventHandler_CollectsRedactedRecords guards #713: with the production
// wiring (redaction wrapping the collector), run_events.jsonl receives masked
// records, not raw logins and e-mails.
func TestEventHandler_CollectsRedactedRecords(t *testing.T) {
	var buf bytes.Buffer
	c := &eventCollector{}
	base := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})
	logger := slog.New(redact.NewHandler(newEventHandler(base, c))).With("author", "Jane Doe")

	logger.Info("mail jane.doe@acme.com", "login", "johndoe", "project", "p1",
		"branch", "feature/home/dashboard", "targetBranch", "fix/Users/export")

	events := c.snapshot()
	if len(events) != 1 {
		t.Fatalf("want 1 event, got %d", len(events))
	}
	raw := fmt.Sprintf("%v", events[0])
	for _, leak := range []string{"jane.doe@acme.com", "johndoe", "Jane Doe"} {
		if strings.Contains(raw, leak) || strings.Contains(buf.String(), leak) {
			t.Errorf("leaked %q: event=%s stderr=%s", leak, raw, buf.String())
		}
	}
    if events[0].Attrs["project"] != "p1" {
        t.Errorf("non-sensitive attr lost: %v", events[0].Attrs)
    }
    for key, want := range map[string]string{
        "branch":       "feature/home/dashboard",
        "targetBranch": "fix/Users/export",
    } {
        if got := events[0].Attrs[key]; got != want {
            t.Errorf("%s: got %v, want %q", key, got, want)
        }
        if !strings.Contains(buf.String(), key+"="+want) {
            t.Errorf("stderr did not preserve %s: %s", key, buf.String())
        }
    }
}
