package downloads

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"messh/internal/files"
	"messh/internal/provider"
	"messh/internal/state"
)

type env struct {
	t     *testing.T
	p     *Provider
	store *files.Store
	root  string // managed state root
	dl    string // stand-in Downloads folder
	deny  string // when set, authorize refuses with this code
	asked []string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, root: t.TempDir(), dl: t.TempDir()}
	store, err := files.NewStore(state.Paths{Root: e.root})
	if err != nil {
		t.Fatal(err)
	}
	store.FreeSpace = func(string) (uint64, uint64, error) { return 1 << 40, 1 << 41, nil }
	e.store = store
	e.p = New(store, func(c provider.Caller, ref, action string) (bool, string) {
		e.asked = append(e.asked, c.DeviceID+"|"+ref+"|"+action)
		if e.deny != "" {
			return false, e.deny
		}
		return true, "trusted_device"
	})
	e.p.dir = func() (string, error) { return e.dl, nil }
	return e
}

var caller = provider.Caller{DeviceID: "peer-1", DeviceName: "laptop", Agent: "claude"}

// put writes a managed file and returns its ref and SHA-256.
func (e *env) put(ref string, data []byte) (string, string) {
	e.t.Helper()
	abs := filepath.Join(e.root, filepath.FromSlash(ref))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(abs, data, 0o600); err != nil {
		e.t.Fatal(err)
	}
	return ref, sum(data)
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func argsOf(ref, digest string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"ref": ref, "sha256": digest})
	return b
}

func (e *env) call(ref, digest string) *mcp.CallToolResult {
	e.t.Helper()
	return e.callCtx(context.Background(), argsOf(ref, digest))
}

func (e *env) callCtx(ctx context.Context, raw json.RawMessage) *mcp.CallToolResult {
	e.t.Helper()
	res, err := e.p.Call(ctx, ToolName, raw, caller)
	if err != nil {
		e.t.Fatalf("Call returned a protocol error: %v", err)
	}
	return res
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

// code returns the error code of a failed result, failing the test when the
// result is a success.
func codeOf(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if !res.IsError {
		t.Fatalf("call succeeded, want an error: %s", text(res))
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var sc struct{ Code string }
	if err := json.Unmarshal(b, &sc); err != nil || sc.Code == "" {
		t.Fatalf("error has no code: %s (%s)", b, text(res))
	}
	return sc.Code
}

func (e *env) saved(res *mcp.CallToolResult) Result {
	e.t.Helper()
	if res.IsError {
		e.t.Fatalf("call failed: %s", text(res))
	}
	var r Result
	if err := json.Unmarshal(res.StructuredContent.(json.RawMessage), &r); err != nil {
		e.t.Fatal(err)
	}
	return r
}

// downloads lists everything in the Downloads folder, staging leftovers included.
func (e *env) downloads() []string {
	e.t.Helper()
	des, err := os.ReadDir(e.dl)
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, de := range des {
		names = append(names, de.Name())
	}
	return names
}

func (e *env) wantEmpty() {
	e.t.Helper()
	if got := e.downloads(); len(got) != 0 {
		e.t.Fatalf("Downloads should be untouched, has %v", got)
	}
}

func (e *env) read(name string) []byte {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.dl, name))
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func TestToolIsDesktopClassWithRequiredHash(t *testing.T) {
	tools := newEnv(t).p.Tools()
	if len(tools) != 1 || tools[0].Class != provider.ClassDesktop || tools[0].Def.Name != "file_download" {
		t.Fatalf("unexpected tools: %+v", tools)
	}
	var s struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
		Additional *bool                      `json:"additionalProperties"`
	}
	if err := json.Unmarshal(tools[0].Def.InputSchema.(json.RawMessage), &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Properties) != 2 || len(s.Required) != 2 || s.Additional == nil || *s.Additional {
		t.Fatalf("schema must take exactly required ref and sha256: %+v", s)
	}
}

func TestSavesTextUnicodeAndBinaryExactly(t *testing.T) {
	big := make([]byte, 3*copyBufSize/2+17) // spans several copy buffers
	rand.NewChaCha8([32]byte{7}).Read(big)
	every := make([]byte, 256)
	for i := range every {
		every[i] = byte(i)
	}
	cases := []struct {
		name string
		ref  string
		data []byte
	}{
		{"text", "ws/job/notes.txt", []byte("plain notes\r\nsecond line\n")},
		{"unicode", "ws/job/unicode-content.md", []byte("héllo — 日本語 🚀 Ωmega\n\u202eRTL\x00NUL")},
		{"all bytes", "ws/job/all-bytes.bin", every},
		{"large binary", "artifacts/svc/render.bin", big},
		{"empty", "ws/job/empty.dat", nil},
		{"punctuation", "ws/job/report (final)[1]@v2+x=y,z.tar.gz", []byte{0x1f, 0x8b, 0x08, 0, 0xff}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			ref, digest := e.put(c.ref, c.data)
			r := e.saved(e.call(ref, strings.ToUpper(digest))) // hex case does not matter
			name := filepath.Base(c.ref)
			if r.Status != "saved" || r.Name != name || r.Ref != ref || r.Folder != "Downloads" || r.Size != int64(len(c.data)) || r.SHA256 != digest {
				t.Fatalf("result = %+v", r)
			}
			if got := e.read(name); !bytes.Equal(got, c.data) {
				t.Fatalf("saved bytes differ from the source (%d vs %d bytes)", len(got), len(c.data))
			}
			if names := e.downloads(); len(names) != 1 || names[0] != name {
				t.Fatalf("Downloads should hold only %q, has %v", name, names)
			}
			if runtime.GOOS != "windows" {
				fi, err := os.Stat(filepath.Join(e.dl, name))
				if err != nil {
					t.Fatal(err)
				}
				if fi.Mode()&^0o600 != 0 {
					t.Fatalf("saved file mode %v must be private and never executable", fi.Mode())
				}
			}
			src, err := os.ReadFile(filepath.Join(e.root, filepath.FromSlash(c.ref)))
			if err != nil || !bytes.Equal(src, c.data) {
				t.Fatal("the managed source must be left in place and unchanged")
			}
		})
	}
}

func TestResultAndErrorsCarryNoBytesOrDevicePaths(t *testing.T) {
	e := newEnv(t)
	secret := []byte("TOP-SECRET-PAYLOAD-0123456789")
	ref, digest := e.put("ws/job/secret.txt", secret)
	res := e.call(ref, digest)
	e.saved(res)
	for _, c := range res.Content {
		if _, ok := c.(*mcp.TextContent); !ok {
			t.Fatalf("result must be text/JSON only, got %T", c)
		}
	}
	all := text(res) + fmt.Sprint(res.StructuredContent)
	b, _ := json.Marshal(res.StructuredContent)
	all += string(b)
	for _, leak := range []string{string(secret), e.dl, e.root} {
		if strings.Contains(all, leak) {
			t.Fatalf("result leaks %q: %s", leak, all)
		}
	}
	// A refusal tells the caller no more.
	again := e.call(ref, digest)
	codeOf(t, again)
	if msg := text(again) + fmt.Sprint(again.StructuredContent); strings.Contains(msg, e.dl) || strings.Contains(msg, e.root) {
		t.Fatalf("error leaks a local path: %s", msg)
	}
	failed := e.call("ws/job/missing.txt", digest)
	codeOf(t, failed)
	if msg := text(failed); strings.Contains(msg, e.root) {
		t.Fatalf("error leaks a local path: %s", msg)
	}
}

func TestHashMismatchSavesNothing(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/data.bin", []byte("original"))

	other := sum([]byte("something else"))
	if got := codeOf(t, e.call(ref, other)); got != CodeHashMismatch {
		t.Fatalf("wrong digest: code %s", got)
	}
	e.wantEmpty()

	// The file changed after its digest was recorded.
	e.put(ref, []byte("tampered after approval"))
	if got := codeOf(t, e.call(ref, digest)); got != CodeHashMismatch {
		t.Fatalf("changed file: code %s", got)
	}
	e.wantEmpty()
}

func TestRequiresWellFormedHash(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/data.bin", []byte("x"))
	for name, bad := range map[string]string{
		"empty": "", "short": digest[:63], "long": digest + "0", "non-hex": strings.Repeat("g", 64),
		"prefixed": "sha256:" + digest, "padded": " " + digest,
	} {
		if got := codeOf(t, e.call(ref, bad)); got != CodeInvalid {
			t.Errorf("%s: code %s, want %s", name, got, CodeInvalid)
		}
	}
	if got := codeOf(t, e.callCtx(context.Background(), json.RawMessage(`{"ref":"ws/job/data.bin"}`))); got != CodeInvalid {
		t.Errorf("missing sha256: code %s", got)
	}
	e.wantEmpty()
}

func TestCallerCannotChooseDestination(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/data.bin", []byte("x"))
	for _, raw := range []string{
		fmt.Sprintf(`{"ref":%q,"sha256":%q,"dir":"/tmp"}`, ref, digest),
		fmt.Sprintf(`{"ref":%q,"sha256":%q,"path":"C:\\Windows"}`, ref, digest),
		fmt.Sprintf(`{"ref":%q,"sha256":%q,"name":"../../evil"}`, ref, digest),
		fmt.Sprintf(`{"ref":%q,"sha256":%q,"overwrite":true}`, ref, digest),
		fmt.Sprintf(`{"ref":%q,"sha256":%q,"mode":"0755"}`, ref, digest),
		fmt.Sprintf(`{"ref":%q,"sha256":%q} {"ref":"ws/x"}`, ref, digest),
		fmt.Sprintf(`{"ref":%q,"sha256":%q}garbage`, ref, digest),
		fmt.Sprintf(`{"ref":[%q],"sha256":%q}`, ref, digest),
		`null`, ``, `[]`, `"ws/job/data.bin"`,
	} {
		if got := codeOf(t, e.callCtx(context.Background(), json.RawMessage(raw))); got != CodeInvalid {
			t.Errorf("%s: code %s, want %s", raw, got, CodeInvalid)
		}
		if _, err := e.p.Approval(context.Background(), ToolName, json.RawMessage(raw), caller); err == nil {
			t.Errorf("%s: Approval accepted it", raw)
		}
	}
	e.wantEmpty()
	if len(e.asked) != 0 {
		t.Fatalf("malformed arguments must not reach authorization: %v", e.asked)
	}
}

func TestRejectsMalformedAndPathLikeRefs(t *testing.T) {
	e := newEnv(t)
	_, digest := e.put("ws/job/ok.txt", []byte("x"))
	e.put("ws/job/.hidden", []byte("x"))
	e.put("ws/job/-rf", []byte("x"))
	e.put("ws/job/evil.lnk", []byte("x"))
	e.put("ws/job/evil.SCF", []byte("x"))
	e.put("ws/job/evil.desktop", []byte("x"))
	e.put("ws/job/nul.txt", []byte("x"))
	for ref, want := range map[string]string{
		"":                      CodeInvalid,
		"/etc/passwd":           CodeInvalid,
		"../outside":            CodeInvalid,
		"ws/../../etc/passwd":   CodeInvalid,
		"ws/job/../job/ok.txt":  CodeInvalid, // collapses to a valid ref but is not canonical
		"ws//job/ok.txt":        CodeInvalid,
		"ws/job/./ok.txt":       CodeInvalid,
		"ws/job/ok.txt/":        CodeInvalid,
		"ws/job/ok.txt/..":      CodeInvalid,
		`ws\job\ok.txt`:         CodeInvalid,
		"C:/Windows/win.ini":    CodeInvalid,
		`C:\Windows\win.ini`:    CodeInvalid,
		"//server/share/file":   CodeInvalid,
		"ws/job/ok.txt:stream":  CodeInvalid, // alternate data stream
		"ws/job/ok.txt::$DATA":  CodeInvalid,
		"ws/job/ok.txt\x00.png": CodeInvalid,
		"laptop:ws/job/ok.txt":  CodeInvalid, // a qualified ref is another device's
		"home/dom/file":         CodeInvalid,
		"ws/job/ok.txt.":        CodeInvalid,
		"ws/job/ok.txt ":        CodeInvalid,
		"ws/job/ok\ntxt":        CodeInvalid,
		"ws/job/ok*.txt":        CodeInvalid,
		"ws/job/ok?.txt":        CodeInvalid,
		"ws/job/ok|txt":         CodeInvalid,
		"ws/job/ok<txt":         CodeInvalid,
		"ws/job/h\u00e9llo.txt": CodeInvalid, // Unicode names cannot be refs
		"ws/job/\u202etxt.exe":  CodeInvalid,
		"ws/job/\u0430pple.txt": CodeInvalid,
		"ws/job/CON":            CodeInvalid, // reserved device names
		"ws/job/con.txt":        CodeInvalid,
		"ws/job/NUL.tar.gz":     CodeInvalid,
		"ws/job/Aux ":           CodeInvalid,
		"ws/job/com1.log":       CodeInvalid,
		"ws/job/LPT9.bin":       CodeInvalid,
		"ws/job/nul.txt":        CodeInvalid, // exists on disk, still refused
		"ws/job/.hidden":        CodeInvalid,
		"ws/job/-rf":            CodeInvalid,
		"ws/job/.messh-x.part":  CodeInvalid,
		"ws/job/evil.lnk":       CodeInvalid,
		"ws/job/evil.SCF":       CodeInvalid,
		"ws/job/evil.desktop":   CodeInvalid,
		"ws/job/ " + "lead.txt": CodeInvalid,
		"ws":                    CodeNotRegular, // roots and directories are not files
		"artifacts":             CodeNotRegular,
		"ws/job":                CodeNotRegular,
		"ws/job/missing.txt":    CodeNotFound,
	} {
		got := codeOf(t, e.call(ref, digest))
		if got != want {
			t.Errorf("ref %q: code %s, want %s", ref, got, want)
		}
		if _, err := e.p.Approval(context.Background(), ToolName, argsOf(ref, digest), caller); err == nil {
			t.Errorf("ref %q: Approval accepted it", ref)
		}
	}
	e.wantEmpty()
}

func TestNameLimits(t *testing.T) {
	long := strings.Repeat("a", maxNameLen+1)
	if _, err := destinationName(long); err == nil {
		t.Error("over-long name accepted")
	}
	if _, err := destinationName(strings.Repeat("a", maxNameLen)); err != nil {
		t.Errorf("name at the limit refused: %v", err)
	}
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "a:b", "a\x00b", "a\tb", "a\u202eb", "a\ufffdb", "bad\xffutf8", "x.", "x ", "COM0", "conin$", "Clock$.txt", "a.url", "A.Library-MS"} {
		if _, err := destinationName(name); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	for _, name := range []string{"a", "a.b.c", "a b", "a-b_c (1).txt", "report[1]@2+3=4,5.pdf", "console.log", "auxiliary.txt", "com10.txt", "lpt.txt", "a.desktopx", "notes.url.txt"} {
		if got, err := destinationName(name); err != nil || got != name {
			t.Errorf("name %q: %v", name, err)
		}
	}
}

func TestSourceMustBeRegularManagedFile(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/real.txt", []byte("real"))
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("real"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(e.root, "ws", "job", "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if got := codeOf(t, e.call("ws/job/link.txt", digest)); got != CodeNotRegular {
		t.Errorf("symlinked source: code %s", got)
	}
	// The parent directory being a link to elsewhere is refused too.
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(e.root, "ws", "dirlink")); err != nil {
		t.Fatal(err)
	}
	if got := codeOf(t, e.call("ws/dirlink/outside.txt", digest)); got != CodeNotRegular {
		t.Errorf("source below a linked directory: code %s", got)
	}
	e.wantEmpty()
	e.saved(e.call(ref, digest))
}

func TestNeverReplacesAnExistingName(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/report.pdf", []byte("new report"))
	existing := filepath.Join(e.dl, "report.pdf")
	if err := os.WriteFile(existing, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := codeOf(t, e.call(ref, digest)); got != CodeDestinationExists {
		t.Fatalf("code %s", got)
	}
	if string(e.read("report.pdf")) != "keep me" {
		t.Fatal("existing file was modified")
	}
	if names := e.downloads(); len(names) != 1 {
		t.Fatalf("staging left behind: %v", names)
	}

	// A directory with that name is a collision too.
	ref2, digest2 := e.put("ws/job/folder", []byte("data"))
	if err := os.Mkdir(filepath.Join(e.dl, "folder"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := codeOf(t, e.call(ref2, digest2)); got != CodeDestinationExists {
		t.Fatalf("directory collision: code %s", got)
	}
}

func TestSecondDownloadOfSameNameIsRefused(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/once.txt", []byte("once"))
	e.saved(e.call(ref, digest))
	if got := codeOf(t, e.call(ref, digest)); got != CodeDestinationExists {
		t.Fatalf("code %s", got)
	}
	if string(e.read("once.txt")) != "once" || len(e.downloads()) != 1 {
		t.Fatalf("Downloads changed: %v", e.downloads())
	}
}

func TestRefusesSymlinkAtDestination(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/doc.txt", []byte("payload"))
	victimDir := t.TempDir()
	victim := filepath.Join(victimDir, "victim.txt")
	if err := os.WriteFile(victim, []byte("do not touch"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(e.dl, "doc.txt")
	for name, target := range map[string]string{
		"file":     victim,
		"dangling": filepath.Join(victimDir, "does-not-exist"),
		"dir":      victimDir,
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.Symlink(target, dst); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			defer os.Remove(dst)
			if got := codeOf(t, e.call(ref, digest)); got != CodeDestinationExists {
				t.Fatalf("code %s", got)
			}
			if got, _ := os.Readlink(dst); got != target {
				t.Fatalf("the link was replaced: now %q", got)
			}
			if b, _ := os.ReadFile(victim); string(b) != "do not touch" {
				t.Fatal("the link target was written through")
			}
			if _, err := os.Stat(filepath.Join(victimDir, "does-not-exist")); err == nil {
				t.Fatal("a dangling link target was created")
			}
			if len(e.downloads()) != 1 {
				t.Fatalf("staging left behind: %v", e.downloads())
			}
		})
	}
}

func TestPublishNeverOverwritesARacingFile(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/race.txt", []byte("from the mesh"))
	dst := filepath.Join(e.dl, "race.txt")

	e.p.beforePublish = func() {
		if err := os.WriteFile(dst, []byte("the user got there first"), 0o644); err != nil {
			t.Error(err)
		}
	}
	if got := codeOf(t, e.call(ref, digest)); got != CodeDestinationExists {
		t.Fatalf("code %s", got)
	}
	if string(e.read("race.txt")) != "the user got there first" {
		t.Fatal("racing file was overwritten")
	}
	if names := e.downloads(); len(names) != 1 {
		t.Fatalf("staging left behind: %v", names)
	}
	os.Remove(dst)

	// Same race, but the newcomer is a symbolic link out of Downloads.
	victim := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(victim, []byte("do not touch"), 0o600)
	e.p.beforePublish = func() {
		if err := os.Symlink(victim, dst); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	if got := codeOf(t, e.call(ref, digest)); got != CodeDestinationExists {
		t.Fatalf("symlink race: code %s", got)
	}
	if b, _ := os.ReadFile(victim); string(b) != "do not touch" {
		t.Fatal("symlink target was overwritten")
	}
	if names := e.downloads(); len(names) != 1 {
		t.Fatalf("staging left behind: %v", names)
	}
}

func TestCancellationSavesNothing(t *testing.T) {
	e := newEnv(t)
	data := make([]byte, 2*copyBufSize)
	ref, digest := e.put("ws/job/big.bin", data)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := codeOf(t, e.callCtx(ctx, argsOf(ref, digest))); got != CodeCancelled {
		t.Fatalf("already cancelled: code %s", got)
	}
	e.wantEmpty()

	// Cancelled after verification, right before publishing.
	ctx, cancel = context.WithCancel(context.Background())
	e.p.beforePublish = cancel
	if got := codeOf(t, e.callCtx(ctx, argsOf(ref, digest))); got != CodeCancelled {
		t.Fatalf("cancelled before publish: code %s", got)
	}
	e.wantEmpty()
}

type cancelAfter struct {
	r      *bytes.Reader
	cancel context.CancelFunc
	after  int
	read   int
}

func (c *cancelAfter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += n
	if c.read >= c.after {
		c.cancel()
	}
	return n, err
}

func TestStreamStopsWhenCancelledMidCopy(t *testing.T) {
	data := make([]byte, 4*copyBufSize)
	ctx, cancel := context.WithCancel(context.Background())
	src := &cancelAfter{r: bytes.NewReader(data), cancel: cancel, after: copyBufSize}
	var dst bytes.Buffer
	_, n, err := stream(ctx, &dst, src, int64(len(data)))
	var oe *opError
	if !errors.As(err, &oe) || oe.code != CodeCancelled {
		t.Fatalf("err = %v, want a cancellation", err)
	}
	if n >= int64(len(data)) {
		t.Fatalf("copy ran to completion (%d bytes) despite cancellation", n)
	}
}

func TestStreamDetectsSourceChangingSize(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 1000)
	for name, want := range map[string]int64{"grew": 999, "shrank": 1001} {
		_, _, err := stream(context.Background(), &bytes.Buffer{}, bytes.NewReader(data), want)
		var oe *opError
		if !errors.As(err, &oe) || oe.code != CodeSourceChanged {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	got, n, err := stream(context.Background(), &bytes.Buffer{}, bytes.NewReader(data), 1000)
	if err != nil || n != 1000 || got != sum(data) {
		t.Fatalf("exact size: %v %d %s", err, n, got)
	}
}

func TestNotEnoughSpaceSavesNothing(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/data.bin", make([]byte, 4096))
	var asked string
	e.store.FreeSpace = func(dir string) (uint64, uint64, error) { asked = dir; return 1 << 20, 1 << 30, nil }
	e.store.ReserveBytes = 1 << 20
	if got := codeOf(t, e.call(ref, digest)); got != CodeNoSpace {
		t.Fatalf("code %s", got)
	}
	if asked != e.dl {
		t.Fatalf("free space measured on %q, want the Downloads folder", asked)
	}
	e.wantEmpty()
}

func TestMissingDownloadsFolder(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/data.bin", []byte("x"))
	e.p.dir = func() (string, error) { return checkDir(filepath.Join(e.dl, "nope")) }
	if got := codeOf(t, e.call(ref, digest)); got != CodeDownloadsMissing {
		t.Fatalf("code %s", got)
	}
	if _, err := os.Stat(filepath.Join(e.dl, "nope")); err == nil {
		t.Fatal("the Downloads folder must never be created")
	}
	if _, err := e.p.Approval(context.Background(), ToolName, argsOf(ref, digest), caller); err == nil {
		t.Fatal("Approval must refuse when there is nowhere to save")
	}
}

func TestAuthorizationGatesEveryStep(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/data.bin", []byte("x"))
	e.deny = "not_trusted"

	var denied []error
	for _, r := range []string{ref, "ws/job/missing.bin", "ws/job"} { // existing, absent and a directory look the same
		res := e.call(r, digest)
		if got := codeOf(t, res); got != "not_trusted" {
			t.Fatalf("%s: code %s", r, got)
		}
		_, err := e.p.Approval(context.Background(), ToolName, argsOf(r, digest), caller)
		if !errors.Is(err, files.ErrCapabilityDenied) {
			t.Fatalf("%s: Approval err = %v", r, err)
		}
		denied = append(denied, err)
		if msg := text(res); msg != text(e.call(ref, digest)) && r == ref {
			t.Fatalf("message differs: %s", msg)
		}
	}
	for _, err := range denied[1:] {
		if err.Error() != denied[0].Error() {
			t.Fatalf("a refused caller learns whether the ref exists: %q vs %q", err, denied[0])
		}
	}
	e.wantEmpty()
	for _, a := range e.asked {
		if !strings.HasSuffix(a, "|read") || !strings.HasPrefix(a, "peer-1|ws/job") {
			t.Errorf("authorize asked %q, want a read of the ref for the caller", a)
		}
	}
	if len(e.asked) == 0 {
		t.Fatal("authorize was never asked")
	}

	e.deny = ""
	e.p.authorize = nil
	if got := codeOf(t, e.call(ref, digest)); got != "not_trusted" {
		t.Fatalf("nil authorize: code %s", got)
	}
	if _, err := e.p.Approval(context.Background(), ToolName, argsOf(ref, digest), caller); !errors.Is(err, files.ErrCapabilityDenied) {
		t.Fatalf("nil authorize: Approval err = %v", err)
	}
	e.wantEmpty()
}

func TestApprovalBindsExactRequest(t *testing.T) {
	e := newEnv(t)
	ref, digest := e.put("ws/job/data.bin", []byte("0123456789"))
	ref2, _ := e.put("ws/job/other.bin", []byte("0123456789"))
	approve := func(r, d string) provider.Approval {
		t.Helper()
		ap, err := e.p.Approval(context.Background(), ToolName, argsOf(r, d), caller)
		if err != nil {
			t.Fatal(err)
		}
		return ap
	}
	a := approve(ref, digest)
	if a.Exact == "" || a.Exact != approve(ref, strings.ToUpper(digest)).Exact {
		t.Fatal("exact hash must be stable and independent of hex case")
	}
	if a.Exact == approve(ref2, digest).Exact {
		t.Fatal("exact hash must change with the ref/name")
	}
	if a.Exact == approve(ref, sum([]byte("different"))).Exact {
		t.Fatal("exact hash must change with the file digest")
	}
	if a.Auto != "" || a.Deferred || len(a.Scopes) != 0 {
		t.Fatalf("approval must be decided by the person for exactly this request: %+v", a)
	}
	details := map[string]string{}
	for _, d := range a.Details {
		details[d.Label] = d.Value
	}
	if details["File"] != ref || details["Save as"] != filepath.Join(e.dl, "data.bin") || details["SHA-256"] != digest || !strings.Contains(details["Size"], "10 bytes") {
		t.Fatalf("details = %v", details)
	}
	if _, warn := details["Warning"]; warn {
		t.Fatal("no collision, so no warning")
	}
	e.wantEmpty()

	// A name that is already taken is flagged for the person, not the caller.
	os.WriteFile(filepath.Join(e.dl, "data.bin"), []byte("x"), 0o644)
	var warned bool
	for _, d := range approve(ref, digest).Details {
		warned = warned || d.Label == "Warning"
	}
	if !warned {
		t.Fatal("collision not flagged in the approval")
	}
	if got := e.downloads(); len(got) != 1 {
		t.Fatalf("Approval touched Downloads: %v", got)
	}

	if _, err := e.p.Approval(context.Background(), "files", argsOf(ref, digest), caller); err == nil {
		t.Fatal("Approval accepted another tool")
	}
	if _, err := e.p.Call(context.Background(), "files", argsOf(ref, digest), caller); err == nil {
		t.Fatal("Call accepted another tool")
	}
}

func TestApprovalDoesNotReadTheFile(t *testing.T) {
	// Describing a call is cheap and leaves the (possibly huge) file unread:
	// a digest that does not match is only discovered when the bytes stream.
	e := newEnv(t)
	ref, _ := e.put("ws/job/data.bin", []byte("abc"))
	if _, err := e.p.Approval(context.Background(), ToolName, argsOf(ref, sum([]byte("zzz"))), caller); err != nil {
		t.Fatal(err)
	}
	if _, err := e.p.Approval(context.Background(), ToolName, argsOf("ws/job/missing.bin", sum(nil)), caller); err == nil {
		t.Fatal("a missing file must not be put to the person")
	}
}

func TestCopyTargetsOnlyTheDownloadsFolder(t *testing.T) {
	// Whatever the ref, the published file sits directly in Downloads.
	e := newEnv(t)
	ref, digest := e.put("ws/a/b/c/deep.txt", []byte("deep"))
	e.saved(e.call(ref, digest))
	names := e.downloads()
	if len(names) != 1 || names[0] != "deep.txt" {
		t.Fatalf("Downloads = %v", names)
	}
	var found []string
	filepath.WalkDir(e.dl, func(p string, d os.DirEntry, err error) error {
		if err == nil && p != e.dl {
			found = append(found, strings.TrimPrefix(p, e.dl))
		}
		return nil
	})
	if len(found) != 1 {
		t.Fatalf("unexpected tree below Downloads: %v", found)
	}
}

func TestPublishNoReplace(t *testing.T) {
	dir := t.TempDir()
	stage := func(content string) string {
		p := filepath.Join(dir, "staged-"+content)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	from, to := stage("one"), filepath.Join(dir, "final")
	if err := publishNoReplace(from, to); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(to); string(b) != "one" {
		t.Fatalf("published content %q", b)
	}
	if _, err := os.Stat(from); err == nil {
		t.Fatal("the staged name must be gone after publishing")
	}

	from = stage("two")
	if err := publishNoReplace(from, to); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("existing name: err = %v, want fs.ErrExist", err)
	}
	if b, _ := os.ReadFile(to); string(b) != "one" {
		t.Fatalf("existing file replaced by %q", b)
	}

	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "nowhere"), dangling); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := publishNoReplace(from, dangling); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("dangling link: err = %v, want fs.ErrExist", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "nowhere")); err == nil {
		t.Fatal("published through a dangling link")
	}
}
