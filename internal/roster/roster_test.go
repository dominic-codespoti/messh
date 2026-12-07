package roster

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testTools() []*mcp.Tool {
	return []*mcp.Tool{
		{
			Name:        "read",
			Description: "Read a file",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"path": map[string]any{"type": "string"}},
				"required":   []any{"path"},
			},
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, Title: "Read"},
		},
		{
			Name:        "write",
			Description: "Write a file",
			InputSchema: map[string]any{"type": "object"},
			Meta:        mcp.Meta{"group": "files"},
		},
	}
}

type fixture struct {
	t      *testing.T
	path   string
	r      *Roster
	events int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "roster.json")
	r, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, path: path, r: r}
	r.OnChange(func() { f.events++ })
	if err := r.Pair("p1", "laptop", "10.0.0.2:1", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	f.events = 0
	return f
}

// set calls SetTools, asserting success, and returns whether it wrote the file
// (the file is deleted first so a write recreates it) and how many listener
// calls it made.
func (f *fixture) set(tools []*mcp.Tool, at time.Time) (wrote bool, events int) {
	f.t.Helper()
	if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		f.t.Fatal(err)
	}
	f.events = 0
	if err := f.r.SetTools("p1", tools, at); err != nil {
		f.t.Fatal(err)
	}
	_, err := os.Stat(f.path)
	return err == nil, f.events
}

func TestSetToolsUnchangedSkipsWriteAndListeners(t *testing.T) {
	f := newFixture(t)
	if wrote, ev := f.set(testTools(), time.Unix(10, 0)); !wrote || ev != 1 {
		t.Fatalf("first fetch: wrote=%v events=%d, want write and one notification", wrote, ev)
	}
	later := time.Unix(20, 0)
	if wrote, ev := f.set(testTools(), later); wrote || ev != 0 {
		t.Fatalf("unchanged: wrote=%v events=%d, want neither", wrote, ev)
	}
	p, _ := f.r.Get("p1")
	if !p.ToolsFetched.Equal(later) {
		t.Fatalf("ToolsFetched = %v, want freshness %v kept in memory", p.ToolsFetched, later)
	}
	// An older timestamp never moves freshness backwards.
	f.set(testTools(), time.Unix(5, 0))
	if p, _ = f.r.Get("p1"); !p.ToolsFetched.Equal(later) {
		t.Fatalf("ToolsFetched went back to %v", p.ToolsFetched)
	}
}

func TestSetToolsFirstEmptyFetchIsStored(t *testing.T) {
	f := newFixture(t)
	if wrote, ev := f.set(nil, time.Unix(10, 0)); !wrote || ev != 1 {
		t.Fatalf("first empty fetch: wrote=%v events=%d, want write and notification", wrote, ev)
	}
	p, _ := f.r.Get("p1")
	if p.ToolsFetched.IsZero() {
		t.Fatal("first empty fetch did not record freshness")
	}
	if wrote, ev := f.set([]*mcp.Tool{}, time.Unix(20, 0)); wrote || ev != 0 {
		t.Fatalf("empty again: wrote=%v events=%d, want neither", wrote, ev)
	}
}

func TestSetToolsRealChangesWriteAndNotify(t *testing.T) {
	base := testTools()
	changes := map[string]func([]*mcp.Tool) []*mcp.Tool{
		"description": func(ts []*mcp.Tool) []*mcp.Tool { ts[0].Description = "Read a file safely"; return ts },
		"nested input schema": func(ts []*mcp.Tool) []*mcp.Tool {
			ts[0].InputSchema.(map[string]any)["properties"].(map[string]any)["path"].(map[string]any)["type"] = "number"
			return ts
		},
		"required list": func(ts []*mcp.Tool) []*mcp.Tool {
			ts[0].InputSchema.(map[string]any)["required"] = []any{}
			return ts
		},
		"annotation":         func(ts []*mcp.Tool) []*mcp.Tool { ts[0].Annotations.ReadOnlyHint = false; return ts },
		"annotation dropped": func(ts []*mcp.Tool) []*mcp.Tool { ts[0].Annotations = nil; return ts },
		"meta":               func(ts []*mcp.Tool) []*mcp.Tool { ts[1].Meta = mcp.Meta{"group": "fs"}; return ts },
		"output schema": func(ts []*mcp.Tool) []*mcp.Tool {
			ts[1].OutputSchema = map[string]any{"type": "string"}
			return ts
		},
		"title": func(ts []*mcp.Tool) []*mcp.Tool { ts[1].Title = "Writer"; return ts },
		"order": func(ts []*mcp.Tool) []*mcp.Tool { ts[0], ts[1] = ts[1], ts[0]; return ts },
		"added": func(ts []*mcp.Tool) []*mcp.Tool {
			return append(ts, &mcp.Tool{Name: "x", InputSchema: map[string]any{}})
		},
		"removed": func(ts []*mcp.Tool) []*mcp.Tool { return ts[:1] },
		"cleared": func(ts []*mcp.Tool) []*mcp.Tool { return nil },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.set(base, time.Unix(10, 0))
			if wrote, ev := f.set(change(testTools()), time.Unix(20, 0)); !wrote || ev != 1 {
				t.Fatalf("wrote=%v events=%d, want write and one notification", wrote, ev)
			}
			// The changed list is now the baseline.
			if wrote, ev := f.set(change(testTools()), time.Unix(30, 0)); wrote || ev != 0 {
				t.Fatalf("repeat of changed list: wrote=%v events=%d, want neither", wrote, ev)
			}
		})
	}
}

func TestSetToolsUnchangedAfterRestart(t *testing.T) {
	f := newFixture(t)
	f.set(testTools(), time.Unix(10, 0))

	r2, err := Load(f.path)
	if err != nil {
		t.Fatal(err)
	}
	events := 0
	r2.OnChange(func() { events++ })
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	// In-memory tools hold typed values; the loaded ones were decoded from JSON.
	if err := r2.SetTools("p1", testTools(), time.Unix(50, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.path); err == nil || events != 0 {
		t.Fatalf("restart with same tools rewrote (stat err=%v) or notified (%d)", err, events)
	}
	if p, _ := r2.Get("p1"); !p.ToolsFetched.Equal(time.Unix(50, 0)) {
		t.Fatalf("ToolsFetched = %v after restart refresh", p.ToolsFetched)
	}

	changed := testTools()
	changed[1].Description = "Write a file atomically"
	if err := r2.SetTools("p1", changed, time.Unix(60, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.path); err != nil || events != 1 {
		t.Fatalf("restart with changed tools: stat err=%v events=%d, want write and notification", err, events)
	}
	r3, err := Load(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := r3.Get("p1"); len(p.Tools) != 2 || p.Tools[1].Description != "Write a file atomically" {
		t.Fatalf("persisted tools = %+v", p.Tools)
	}
}

func TestSetToolsRetriesFailedSaveEvenIfUnchanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "roster.json")
	r, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	events := 0
	r.OnChange(func() { events++ })
	if err := r.Pair("p1", "laptop", "10.0.0.2:1", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}

	// Block the directory with a file so the next save fails.
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Dir(path), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.SetTools("p1", testTools(), time.Unix(10, 0)); err == nil {
		t.Fatal("SetTools succeeded though the roster could not be written")
	}
	// Memory has the tools, so the same list is "unchanged" but must still retry.
	if err := r.SetTools("p1", testTools(), time.Unix(20, 0)); err == nil {
		t.Fatal("unchanged retry hid the earlier save failure")
	}
	before := events

	if err := os.Remove(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	if err := r.SetTools("p1", testTools(), time.Unix(30, 0)); err != nil {
		t.Fatalf("retry after fixing the directory: %v", err)
	}
	if events != before {
		t.Fatalf("silent retry notified listeners (%d -> %d)", before, events)
	}
	r2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := r2.Get("p1"); len(p.Tools) != 2 {
		t.Fatalf("retry did not persist tools: %+v", p.Tools)
	}
	// Once saved, the next unchanged fetch goes quiet again.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := r.SetTools("p1", testTools(), time.Unix(40, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("unchanged fetch wrote after a successful save")
	}
}

func TestSetToolsUnknownPeerIsNoop(t *testing.T) {
	f := newFixture(t)
	if err := f.r.SetTools("nope", testTools(), time.Unix(10, 0)); err != nil || f.events != 0 {
		t.Fatalf("err=%v events=%d", err, f.events)
	}
}

func bigTools(n int64) []*mcp.Tool {
	return []*mcp.Tool{{
		Name:        "count",
		InputSchema: map[string]any{"type": "object", "maximum": n},
	}}
}

func TestSetToolsDistinguishesLargeIntegers(t *testing.T) {
	const big = int64(1<<53) + 1
	f := newFixture(t)
	f.set(bigTools(big), time.Unix(10, 0))
	// big and big+1 round to the same float64; they are different schemas.
	if wrote, ev := f.set(bigTools(big+1), time.Unix(20, 0)); !wrote || ev != 1 {
		t.Fatalf("adjacent large integer: wrote=%v events=%d, want write and notification", wrote, ev)
	}

	// Across a restart the stored number must stay exact too.
	r2, err := Load(f.path)
	if err != nil {
		t.Fatal(err)
	}
	events := 0
	r2.OnChange(func() { events++ })
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	if err := r2.SetTools("p1", bigTools(big+1), time.Unix(30, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.path); err == nil || events != 0 {
		t.Fatalf("same large integer after restart rewrote (stat err=%v) or notified (%d)", err, events)
	}
	if err := r2.SetTools("p1", bigTools(big), time.Unix(40, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.path); err != nil || events != 1 {
		t.Fatalf("different large integer after restart: stat err=%v events=%d, want write and notification", err, events)
	}
}
