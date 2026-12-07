// Package clipboard provides the per-device clipboard_set tool: an explicit,
// approved write of plain text to the device's desktop clipboard.
//
// The tool is write-only. There is no read, paste, mirroring or watching. The
// text, or any excerpt or preview of it, is never logged, echoed in a result,
// or put in an error message or approval, so it cannot reach the pending
// approval view or the audit log. Each call asks
// the device's owner to allow exactly this text, identified by Exact, which is
// bound to the SHA-256 of the whole text, so "allow once" cannot be replayed
// with different text. The prompt shows only sizes and the target clipboard.
// Helper program output is never reported either.
//
// Text rules: UTF-8, 1 byte to MaxTextBytes, no NUL. Empty text is rejected
// rather than treated as "clear the clipboard", because clearing is not
// uniformly available across the supported helpers and clipboard_set is not
// a way to wipe the user's clipboard.
//
// The tool is advertised on every platform. Whether the device can honour it
// is decided when a call is gated (before any prompt) and again when it runs:
// a headless Linux node, a Windows service in session 0, or a missing helper
// gets an honest coded error, never a fabricated success.
package clipboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"messh/internal/provider"
)

// ToolSet is the tool's name.
const ToolSet = "clipboard_set"

// MaxTextBytes is the largest text clipboard_set accepts, in UTF-8 bytes.
const MaxTextBytes = 64 * 1024

// maxArgsBytes bounds the raw JSON arguments before decoding: every byte of
// text may need a six-byte \u00XX escape, plus a little envelope.
const maxArgsBytes = 6*MaxTextBytes + 256

// callTimeout bounds one write end to end, including helper startup.
const callTimeout = 10 * time.Second

// Stable error codes (provider.ErrorFrom surfaces them as structured content).
const (
	CodeInvalidArguments = "invalid_arguments"
	CodeTextEmpty        = "text_empty"
	CodeTextTooLarge     = "text_too_large"
	CodeTextInvalid      = "text_invalid"
	CodeNoSession        = "desktop_session_unavailable"
	CodeToolMissing      = "clipboard_tool_missing"
	CodeUnsupported      = "unsupported_platform"
	CodeBusy             = "clipboard_busy"
	CodeFailed           = "clipboard_failed"
	CodeTimeout          = "clipboard_timeout"
)

// Error is a clipboard failure with a stable code. Its message never
// contains clipboard text.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string     { return e.Message }
func (e *Error) ErrorCode() string { return e.Code }

func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// backend is the platform half: it resolves the device's clipboard and writes
// to it. Implementations must not put text in errors.
type backend interface {
	// Check reports, without touching the clipboard, where a write would go
	// (a short human label such as "Wayland (wl-copy)") or why it cannot.
	Check() (target string, err error)
	// Set replaces the clipboard's text and returns once the clipboard holds
	// it and will keep holding it after Set returns. method names the helper
	// or API used.
	Set(ctx context.Context, text string) (method string, err error)
}

// Provider implements provider.Provider and provider.Gated.
type Provider struct {
	be backend
	mu sync.Mutex // one clipboard write at a time
}

// New returns the provider for this platform.
func New() *Provider { return &Provider{be: newBackend()} }

// Name is the provider name.
func (p *Provider) Name() string { return "clipboard" }

const schema = `{"type":"object","properties":{` +
	`"text":{"type":"string","minLength":1,"description":"Plain UTF-8 text to place on the clipboard: 1 byte to 65536 bytes, no NUL characters"}` +
	`},"required":["text"],"additionalProperties":false}`

// Tools lists clipboard_set.
func (p *Provider) Tools() []provider.Tool {
	return []provider.Tool{{
		Class: provider.ClassDesktop,
		Def: &mcp.Tool{
			Name: ToolSet,
			Description: "Replace this device's desktop clipboard with plain text, after the device's owner approves exactly this text. " +
				"Write-only: it cannot read or watch the clipboard. text must be 1 to 65536 UTF-8 bytes with no NUL; empty text is rejected (it does not clear the clipboard). " +
				"Returns {status:\"set\", method, bytes, characters, lines}; the text is never echoed. " +
				"On Windows line breaks are stored as CRLF. Fails with desktop_session_unavailable on a device with no graphical session " +
				"and clipboard_tool_missing on Linux without wl-copy (Wayland) or xclip/xsel (X11). The previous clipboard contents are lost.",
			InputSchema: json.RawMessage(schema),
		},
	}}
}

type setArgs struct {
	Text *string `json:"text"`
}

// parse validates the raw arguments and returns the text.
func parse(raw json.RawMessage) (string, error) {
	if len(raw) > maxArgsBytes {
		return "", errf(CodeTextTooLarge, "text is larger than the %d byte limit", MaxTextBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var a setArgs
	if err := dec.Decode(&a); err != nil {
		return "", errf(CodeInvalidArguments, "invalid arguments: expected {\"text\": string}")
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", errf(CodeInvalidArguments, "invalid arguments: unexpected data after the JSON object")
	}
	if a.Text == nil {
		return "", errf(CodeInvalidArguments, "text is required")
	}
	return validateText(*a.Text)
}

func validateText(text string) (string, error) {
	switch {
	case text == "":
		return "", errf(CodeTextEmpty, "text is empty: clipboard_set does not clear the clipboard")
	case len(text) > MaxTextBytes:
		return "", errf(CodeTextTooLarge, "text is %d bytes; the limit is %d", len(text), MaxTextBytes)
	case !utf8.ValidString(text):
		return "", errf(CodeTextInvalid, "text is not valid UTF-8")
	case strings.IndexByte(text, 0) >= 0:
		return "", errf(CodeTextInvalid, "text contains a NUL character")
	}
	return text, nil
}

// stats are the safe-to-show facts about a text.
type stats struct {
	Bytes      int `json:"bytes"`
	Characters int `json:"characters"`
	Lines      int `json:"lines"`
}

func statsOf(text string) stats {
	return stats{
		Bytes:      len(text),
		Characters: utf8.RuneCountInString(text),
		Lines:      strings.Count(text, "\n") + 1,
	}
}

// exactOf identifies one precise request: the tool and the digest of the whole
// text.
func exactOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "clipboard_set:sha256:" + hex.EncodeToString(sum[:])
}

// Approval builds the prompt. It refuses text the call would refuse and a
// device that cannot take a clipboard write, so nobody is asked to approve a
// call that cannot succeed.
func (p *Provider) Approval(_ context.Context, tool string, raw json.RawMessage, caller provider.Caller) (provider.Approval, error) {
	if tool != ToolSet {
		return provider.Approval{}, fmt.Errorf("unknown tool %q", tool)
	}
	text, err := parse(raw)
	if err != nil {
		return provider.Approval{}, err
	}
	target, err := p.be.Check()
	if err != nil {
		return provider.Approval{}, err
	}
	st := statsOf(text)
	details := []provider.Detail{
		{Label: "Action", Value: "Replace this device's clipboard text (the current contents are lost)"},
		{Label: "Clipboard", Value: target},
		{Label: "Size", Value: fmt.Sprintf("%d characters, %d bytes, %d lines", st.Characters, st.Bytes, st.Lines)},
	}
	if who := callerLabel(caller); who != "" {
		details = append(details, provider.Detail{Label: "Requested by", Value: who})
	}
	return provider.Approval{
		Title:   "Set the clipboard text",
		Details: details,
		// No Always-allow scopes: a standing permission would let a caller
		// overwrite the clipboard with anything, e.g. a command meant to be
		// pasted. Only this exact text can be approved.
		Exact: exactOf(text),
	}, nil
}

// Call writes the text. The node has already gated the call; the text and the
// session are validated again here rather than trusted.
func (p *Provider) Call(ctx context.Context, tool string, raw json.RawMessage, _ provider.Caller) (*mcp.CallToolResult, error) {
	if tool != ToolSet {
		return nil, fmt.Errorf("unknown tool %q", tool)
	}
	text, err := parse(raw)
	if err != nil {
		return provider.ErrorFrom(err, ToolSet), nil
	}
	if _, err := p.be.Check(); err != nil {
		return provider.ErrorFrom(err, ToolSet), nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	method, err := p.be.Set(ctx, text)
	if err != nil {
		var ce *Error
		if errors.As(err, &ce) {
			return provider.ErrorFrom(ce, ToolSet), nil
		}
		return provider.ErrorFrom(errf(CodeFailed, "could not set the clipboard"), ToolSet), nil
	}
	return provider.JSONResult(struct {
		Status string `json:"status"`
		Method string `json:"method"`
		stats
	}{Status: "set", Method: method, stats: statsOf(text)})
}

func callerLabel(c provider.Caller) string {
	switch {
	case c.Agent != "" && c.DeviceName != "":
		return c.Agent + " on " + c.DeviceName
	case c.DeviceName != "":
		return c.DeviceName
	case c.Agent != "":
		return c.Agent
	}
	return c.DeviceID
}
