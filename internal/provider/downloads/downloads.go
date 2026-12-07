// Package downloads provides the file_download tool: it saves one managed
// file (a ws/ or artifacts/ ref on this device) as a new file in the
// device user's normal Downloads folder, after the person approves exactly
// that file.
//
// The destination is never chosen by the caller. The file name is the last
// segment of the validated ref, the folder is the operating system's own
// Downloads folder (XDG user-dirs on Linux, the Downloads known folder on
// Windows), and the call must carry the SHA-256 the caller expects. The
// approval binds ref, name and digest; the bytes are streamed into a private
// staging directory inside Downloads, verified, and only then published
// under their final name without ever replacing anything. Nothing is opened,
// nothing is made executable, and no file bytes travel through MCP.
package downloads

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"messh/internal/files"
	"messh/internal/provider"
)

// ToolName is the name of the tool this package provides.
const ToolName = "file_download"

// Error codes carried in the structured content of a failed call.
const (
	CodeInvalid           = "invalid_request"
	CodeNotFound          = "not_found"
	CodeNotRegular        = "not_regular"
	CodeHashMismatch      = "hash_mismatch"
	CodeSourceChanged     = "source_changed"
	CodeDestinationExists = "destination_exists"
	CodeDownloadsMissing  = "downloads_unavailable"
	CodeNoSpace           = "no_space"
	CodeCancelled         = "cancelled"
	CodeIO                = "io_error"
)

const (
	// maxNameLen bounds the destination name (bytes), leaving room below the
	// usual 255-byte file name limit and Windows path limits.
	maxNameLen = 200
	// stagePrefix names the private staging directory inside Downloads.
	stagePrefix = ".messh-download-"
	stageFile   = "payload.part"
	copyBufSize = 256 << 10
	folderLabel = "Downloads"
)

// Provider implements provider.Provider and provider.Gated for file_download.
type Provider struct {
	store     *files.Store
	authorize func(provider.Caller, string, string) (bool, string)

	// dir returns the genuine Downloads folder of the user running the node.
	dir func() (string, error)
	// beforePublish runs after the bytes are staged and verified and
	// immediately before they are published. Tests use it to simulate races.
	beforePublish func()
}

// New returns the provider. authorize is the node's file-access decision; it
// is asked for "read" access to the ref before anything on disk is touched,
// both when the call is described for approval and when it runs. A nil
// authorize refuses every call.
func New(store *files.Store, authorize func(provider.Caller, string, string) (bool, string)) *Provider {
	return &Provider{store: store, authorize: authorize, dir: userDownloadsDir}
}

func (p *Provider) Name() string { return "downloads" }

const schema = `{"type":"object","properties":{` +
	`"ref":{"type":"string","description":"ws/... or artifacts/... file on this device. Its last path segment becomes the file name in Downloads."},` +
	`"sha256":{"type":"string","pattern":"^[0-9a-fA-F]{64}$","description":"SHA-256 (64 hex digits) of the file's bytes, as mesh_copy or files stat reports it. The person approves this exact digest and the save is refused if the bytes differ."}` +
	`},"required":["ref","sha256"],"additionalProperties":false}`

func (p *Provider) Tools() []provider.Tool {
	no := false
	return []provider.Tool{{
		Class: provider.ClassDesktop,
		Def: &mcp.Tool{
			Name: ToolName,
			Description: "Save one file from this device's ws/ or artifacts/ into the person's normal Downloads folder, " +
				"as a new file named after the ref's last segment. You cannot choose the folder or name. The person " +
				"approves this exact ref and sha256 first; the file is verified against sha256 and is never overwritten " +
				"(an existing name is refused), opened, or made executable. Returns {status, ref, name, folder, size, sha256}, " +
				"never file contents.",
			InputSchema: json.RawMessage(schema),
			Annotations: &mcp.ToolAnnotations{
				Title:           "Save a file to Downloads",
				DestructiveHint: &no,
				OpenWorldHint:   &no,
			},
		},
	}}
}

// Result is the file_download result. It describes the saved file; it never
// carries the folder's location or any file bytes.
type Result struct {
	Status string `json:"status"`
	Ref    string `json:"ref"`
	Name   string `json:"name"`
	Folder string `json:"folder"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type args struct {
	Ref    string `json:"ref"`
	SHA256 string `json:"sha256"`
}

// opError is a failure with a stable code for agent consumers.
type opError struct{ code, msg string }

func (e *opError) Error() string     { return e.msg }
func (e *opError) ErrorCode() string { return e.code }

func fail(code, format string, a ...any) error {
	return &opError{code: code, msg: fmt.Sprintf(format, a...)}
}

// ioFail reports a local I/O failure without the absolute paths in the OS
// error, which belong to this device's user.
func ioFail(step string, err error) error {
	var pe *fs.PathError
	var le *os.LinkError
	switch {
	case errors.As(err, &pe):
		err = pe.Err
	case errors.As(err, &le):
		err = le.Err
	}
	return fail(CodeIO, "%s: %v", step, err)
}

// request is a validated call.
type request struct {
	ref  files.Ref
	name string
	sum  string // lower-case hex SHA-256 the caller expects
}

func decode(raw json.RawMessage) (args, error) {
	var a args
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return a, fail(CodeInvalid, "invalid arguments: need exactly ref and sha256")
	}
	if _, err := dec.Token(); err != io.EOF {
		return a, fail(CodeInvalid, "invalid arguments: trailing data")
	}
	return a, nil
}

var sumRE = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// prepare validates the arguments and asks the node whether the caller may
// read the ref. Nothing on disk is consulted before authorize allows it, so
// an unauthorised caller cannot learn whether a ref or a name exists.
func (p *Provider) prepare(raw json.RawMessage, caller provider.Caller) (request, error) {
	a, err := decode(raw)
	if err != nil {
		return request{}, err
	}
	if !sumRE.MatchString(a.SHA256) {
		return request{}, fail(CodeInvalid, "sha256 is required: 64 hex digits of the file's SHA-256")
	}
	ref, err := files.ParseRef(a.Ref)
	if err != nil {
		return request{}, fail(CodeInvalid, "invalid ref: %v", err)
	}
	if string(ref) != a.Ref {
		return request{}, fail(CodeInvalid, "ref %q is not in canonical form (expected %q)", a.Ref, ref)
	}
	if !strings.Contains(string(ref), "/") {
		return request{}, fail(CodeNotRegular, "%s is a root, not a file", ref)
	}
	name, err := destinationName(path.Base(string(ref)))
	if err != nil {
		return request{}, err
	}
	if p.authorize == nil {
		return request{}, &files.CapabilityDeniedError{Code: "not_trusted"}
	}
	if allowed, code := p.authorize(caller, string(ref), "read"); !allowed {
		return request{}, &files.CapabilityDeniedError{Code: code}
	}
	return request{ref: ref, name: name, sum: strings.ToLower(a.SHA256)}, nil
}

// blockedExts are shell link and launcher formats that act when a folder
// merely displays them (credential-leaking icons, auto-run launchers).
var blockedExts = map[string]bool{
	".lnk": true, ".url": true, ".scf": true, ".library-ms": true,
	".searchconnector-ms": true, ".search-ms": true, ".desktop": true,
}

var deviceNameRE = regexp.MustCompile(`(?i)^(con|prn|aux|nul|conin\$|conout\$|clock\$|com[0-9]|lpt[0-9])$`)

// destinationName checks a name taken from a ref. refs are already limited to
// a narrow ASCII alphabet; this repeats the file-system-facing rules so the
// name is safe on Linux and Windows whatever the ref rules become.
func destinationName(name string) (string, error) {
	bad := func(why string) (string, error) {
		return "", fail(CodeInvalid, "%q cannot be saved to Downloads: %s", name, why)
	}
	switch {
	case name == "" || name == "." || name == "..":
		return bad("not a file name")
	case len(name) > maxNameLen:
		return bad("name is too long")
	case !utf8.ValidString(name):
		return bad("name is not valid UTF-8")
	}
	for _, r := range name {
		if r == unicode.ReplacementChar || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) ||
			unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || strings.ContainsRune(`<>:"/\|?*`, r) {
			return bad("name contains a character that is unsafe in file names")
		}
	}
	switch name[0] {
	case '.':
		return bad("hidden names are not allowed")
	case '-':
		return bad("names starting with '-' are not allowed")
	case ' ':
		return bad("names starting with a space are not allowed")
	}
	if last := name[len(name)-1]; last == '.' || last == ' ' {
		return bad("names ending with a dot or space are not allowed")
	}
	stem, _, _ := strings.Cut(name, ".")
	if deviceNameRE.MatchString(strings.TrimRight(stem, " ")) {
		return bad("reserved device name")
	}
	if blockedExts[strings.ToLower(path.Ext(name))] {
		return bad("shell link and launcher file types are not delivered to Downloads")
	}
	return name, nil
}

// exact identifies this precise request: ref, destination name and the
// digest of the bytes the person approved.
func exact(r request) string {
	b, _ := json.Marshal(map[string]any{"v": 1, "tool": ToolName, "ref": r.ref, "name": r.name, "sha256": r.sum})
	h := sha256.Sum256(b)
	return "desktop:file_download:" + hex.EncodeToString(h[:])
}

// Approval implements provider.Gated. It authorises the caller, then checks
// cheaply (without reading file contents) that the call can run, so the
// person is never asked about a call that must fail. There are no "always
// allow" scopes beyond the exact request.
func (p *Provider) Approval(_ context.Context, tool string, raw json.RawMessage, caller provider.Caller) (provider.Approval, error) {
	if tool != ToolName {
		return provider.Approval{}, fmt.Errorf("unknown tool %q", tool)
	}
	req, err := p.prepare(raw, caller)
	if err != nil {
		return provider.Approval{}, err
	}
	in, err := p.store.Stat(string(req.ref), false)
	if err != nil {
		return provider.Approval{}, sourceError(err)
	}
	if in.IsDir {
		return provider.Approval{}, fail(CodeNotRegular, "%s is a directory; only files can be saved", req.ref)
	}
	dir, err := p.dir()
	if err != nil {
		return provider.Approval{}, err
	}
	dst := filepath.Join(dir, req.name)
	details := []provider.Detail{
		{Label: "File", Value: string(req.ref)},
		{Label: "Save as", Value: dst},
		{Label: "Size", Value: byteCount(in.Size)},
		{Label: "SHA-256", Value: req.sum},
	}
	// This note is for the person only; the caller is not told that a name
	// exists in Downloads until after the person has agreed.
	if _, err := os.Lstat(dst); err == nil {
		details = append(details, provider.Detail{Label: "Warning", Value: "A file with this name already exists there; the save will be refused."})
	}
	return provider.Approval{
		Title:   "Save a file to Downloads",
		Details: details,
		Exact:   exact(req),
	}, nil
}

func byteCount(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d bytes", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB (%d bytes)", float64(n)/float64(div), "KMGTPE"[exp], n)
}

// sourceError maps a store error to a coded error without absolute paths.
func sourceError(err error) error {
	switch {
	case errors.Is(err, files.ErrNotFound):
		return fail(CodeNotFound, "%v", err)
	case errors.Is(err, files.ErrIsDirectory):
		return fail(CodeNotRegular, "%v", err)
	case errors.Is(err, files.ErrNotRegular):
		return fail(CodeNotRegular, "%v", err)
	case errors.Is(err, files.ErrInvalid):
		return fail(CodeInvalid, "%v", err)
	}
	return ioFail("read source", err)
}

// Call implements provider.Provider.
func (p *Provider) Call(ctx context.Context, tool string, raw json.RawMessage, caller provider.Caller) (*mcp.CallToolResult, error) {
	if tool != ToolName {
		return nil, fmt.Errorf("unknown tool %q", tool)
	}
	req, err := p.prepare(raw, caller)
	if err != nil {
		return provider.ErrorFrom(err, ToolName), nil
	}
	res, err := p.save(ctx, req)
	if err != nil {
		return provider.ErrorFrom(err, ToolName), nil
	}
	return provider.JSONResult(res)
}

func cancelled(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fail(CodeCancelled, "cancelled before the file was saved: %v", err)
	}
	return nil
}

// save streams the source into a private staging directory under Downloads,
// verifies it, and publishes it under its final name without replacing
// anything. Every failure removes the staging directory.
func (p *Provider) save(ctx context.Context, req request) (Result, error) {
	if err := cancelled(ctx); err != nil {
		return Result{}, err
	}
	src, info, err := p.store.OpenFile(string(req.ref))
	if err != nil {
		return Result{}, sourceError(err)
	}
	defer src.Close()

	dir, err := p.dir()
	if err != nil {
		return Result{}, err
	}
	dst := filepath.Join(dir, req.name)
	if err := absent(dst); err != nil {
		return Result{}, err
	}
	if err := p.checkSpace(dir, info.Size); err != nil {
		return Result{}, err
	}

	stage, err := os.MkdirTemp(dir, stagePrefix+"*")
	if err != nil {
		return Result{}, ioFail("create staging folder", err)
	}
	defer os.RemoveAll(stage)
	staged := filepath.Join(stage, stageFile)
	out, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return Result{}, ioFail("create staging file", err)
	}
	sum, n, err := stream(ctx, out, src, info.Size)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Result{}, err
	}
	if sum != req.sum {
		return Result{}, fail(CodeHashMismatch, "the file's SHA-256 is %s, not the approved %s; nothing was saved", sum, req.sum)
	}
	if p.beforePublish != nil {
		p.beforePublish()
	}
	if err := cancelled(ctx); err != nil {
		return Result{}, err
	}
	if err := publishNoReplace(staged, dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Result{}, existsError()
		}
		if errors.Is(err, errNoAtomicPublish) {
			return Result{}, fail(CodeIO, "this Downloads folder's file system cannot publish a file without risking replacement; nothing was saved")
		}
		return Result{}, ioFail("save file", err)
	}
	return Result{Status: "saved", Ref: string(req.ref), Name: req.name, Folder: folderLabel, Size: n, SHA256: sum}, nil
}

func existsError() error {
	return fail(CodeDestinationExists, "a file or folder with this name already exists in Downloads; nothing was saved or changed")
}

// absent fails when anything, including a symbolic link (dangling or not),
// already occupies the destination name.
func absent(dst string) error {
	_, err := os.Lstat(dst)
	switch {
	case err == nil:
		return existsError()
	case errors.Is(err, fs.ErrNotExist):
		return nil
	}
	return ioFail("check destination", err)
}

// checkSpace keeps the same free-space reserve the managed store keeps.
func (p *Provider) checkSpace(dir string, size int64) error {
	if p.store.FreeSpace == nil {
		return nil
	}
	free, total, err := p.store.FreeSpace(dir)
	if err != nil {
		return fail(CodeIO, "cannot determine free disk space in Downloads")
	}
	reserve := p.store.ReserveBytes
	if pc := p.store.ReservePercent; pc > 0 && total/100*pc < reserve {
		reserve = total / 100 * pc
	}
	need := uint64(size)
	if free < need || free-need < reserve {
		return fail(CodeNoSpace, "not enough free disk space in Downloads for this file")
	}
	return nil
}

// stream copies exactly want bytes from src to dst, hashing them, and stops
// at the next read once ctx is done. A source that grows or shrinks while it
// is read fails with CodeSourceChanged.
func stream(ctx context.Context, dst io.Writer, src io.Reader, want int64) (sum string, n int64, err error) {
	h := sha256.New()
	buf := make([]byte, copyBufSize)
	for {
		if err := cancelled(ctx); err != nil {
			return "", n, err
		}
		// One byte past want reveals growth.
		room := int64(len(buf))
		if left := want + 1 - n; left < room {
			room = left
		}
		m, rerr := src.Read(buf[:room])
		if m > 0 {
			n += int64(m)
			if n > want {
				return "", n, fail(CodeSourceChanged, "the source file grew while it was being copied; nothing was saved")
			}
			h.Write(buf[:m])
			if _, werr := dst.Write(buf[:m]); werr != nil {
				return "", n, ioFail("write staging file", werr)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", n, ioFail("read source", rerr)
		}
	}
	if n != want {
		return "", n, fail(CodeSourceChanged, "the source file shrank while it was being copied; nothing was saved")
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func noDownloads() error {
	return fail(CodeDownloadsMissing, "this device has no usable Downloads folder; its owner must create or configure one")
}

// checkDir confirms dir is an existing directory and returns it.
func checkDir(dir string) (string, error) {
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return "", noDownloads()
	}
	return dir, nil
}

// errNoAtomicPublish reports a Downloads file system that cannot link or
// rename without replacement semantics, so no safe publish exists.
var errNoAtomicPublish = errors.New("file system cannot publish a file without replacing")
