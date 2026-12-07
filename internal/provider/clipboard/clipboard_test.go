package clipboard

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"messh/internal/provider"
)

type fakeBackend struct {
	checkErr error
	setErr   error
	got      []string
	target   string
}

func (f *fakeBackend) Check() (string, error) {
	if f.checkErr != nil {
		return "", f.checkErr
	}
	if f.target == "" {
		return "Fake clipboard", nil
	}
	return f.target, nil
}

func (f *fakeBackend) Set(_ context.Context, text string) (string, error) {
	if f.setErr != nil {
		return "", f.setErr
	}
	f.got = append(f.got, text)
	return "fake", nil
}

func argsJSON(t *testing.T, text string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func codeOf(err error) string {
	var c interface{ ErrorCode() string }
	if errors.As(err, &c) {
		return c.ErrorCode()
	}
	return ""
}

func resultText(r *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

func TestToolIsGatedDesktopAndSetOnly(t *testing.T) {
	tools := New().Tools()
	if len(tools) != 1 || tools[0].Def.Name != "clipboard_set" || tools[0].Class != provider.ClassDesktop {
		t.Fatalf("tools = %+v", tools)
	}
	var _ provider.Gated = New()
}

func TestParseValidation(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		code string
	}{
		{"missing text", `{}`, CodeInvalidArguments},
		{"null text", `{"text":null}`, CodeInvalidArguments},
		{"wrong type", `{"text":5}`, CodeInvalidArguments},
		{"unknown field", `{"text":"a","target":"primary"}`, CodeInvalidArguments},
		{"trailing data", `{"text":"a"}{"text":"b"}`, CodeInvalidArguments},
		{"no arguments", ``, CodeInvalidArguments},
		{"empty", `{"text":""}`, CodeTextEmpty},
		{"NUL", `{"text":"a\u0000b"}`, CodeTextInvalid},
		{"one byte over", string(argsJSON(t, strings.Repeat("a", MaxTextBytes+1))), CodeTextTooLarge},
		{"escape-inflated arguments", `{"text":"` + strings.Repeat(`\u0001`, MaxTextBytes+1) + `"}`, CodeTextTooLarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parse(json.RawMessage(tc.raw))
			if err == nil || codeOf(err) != tc.code {
				t.Fatalf("parse(%.60q) = %v (code %q), want code %q", tc.raw, err, codeOf(err), tc.code)
			}
			if strings.Contains(err.Error(), "aaaa") {
				t.Fatalf("error carries text: %.80s", err)
			}
		})
	}
	for _, text := range []string{
		"x",
		strings.Repeat("a", MaxTextBytes),
		strings.Repeat("é", MaxTextBytes/2), // exactly the byte limit, multi-byte
		"line one\r\nline two\n\tindent\n日本語 😀 e\u0301\n",
		`quotes " and \ backslash and $(not run) ; rm -rf`,
	} {
		got, err := parse(argsJSON(t, text))
		if err != nil || got != text {
			t.Fatalf("parse(%.40q) = %.40q, %v", text, got, err)
		}
	}
}

// fragments returns the secret and the partial excerpts of it a leak could
// take: the ends, the middle, and a short window.
func fragments(secret string) []string {
	return []string{secret, secret[:12], secret[len(secret)-12:], secret[8:20], secret[4:9]}
}

func assertNoFragments(t *testing.T, what, got, secret string) {
	t.Helper()
	for _, f := range fragments(secret) {
		if strings.Contains(got, f) {
			t.Errorf("%s contains %q of the clipboard text: %s", what, f, got)
		}
	}
}

func TestApprovalBindsExactToTextWithoutLeakingIt(t *testing.T) {
	p := &Provider{be: &fakeBackend{target: "Wayland clipboard (wl-copy)"}}
	secret := "correct horse battery staple\nsecond line ünï 😀"
	ctx := context.Background()
	caller := provider.Caller{DeviceID: "d1", DeviceName: "laptop", Agent: "claude"}

	a1, err := p.Approval(ctx, ToolSet, argsJSON(t, secret), caller)
	if err != nil {
		t.Fatal(err)
	}
	a2, _ := p.Approval(ctx, ToolSet, argsJSON(t, secret), provider.Caller{DeviceID: "other"})
	a3, _ := p.Approval(ctx, ToolSet, argsJSON(t, secret+"."), caller)
	if a1.Exact == "" || a1.Exact != a2.Exact || a1.Exact == a3.Exact {
		t.Fatalf("Exact must depend on the text alone: %q %q %q", a1.Exact, a2.Exact, a3.Exact)
	}
	if len(a1.Scopes) != 0 || a1.Deferred || a1.Auto != "" {
		t.Fatalf("approval must be exact-only and synchronous: %+v", a1)
	}
	serialized, err := json.Marshal(a1)
	if err != nil {
		t.Fatal(err)
	}
	assertNoFragments(t, "serialized approval", string(serialized), secret)
	labels := map[string]string{}
	for _, d := range a1.Details {
		labels[d.Label] = d.Value
	}
	if len(labels) != len(a1.Details) || labels["Clipboard"] != "Wayland clipboard (wl-copy)" ||
		labels["Requested by"] != "claude on laptop" || labels["Size"] != "46 characters, 51 bytes, 2 lines" {
		t.Fatalf("details = %v", labels)
	}
	if _, ok := labels["Text"]; ok {
		t.Fatal("the prompt must not show the text")
	}
}

func TestApprovalRefusesBeforePrompting(t *testing.T) {
	ctx := context.Background()
	noSession := errf(CodeNoSession, "no session")
	p := &Provider{be: &fakeBackend{checkErr: noSession}}
	if _, err := p.Approval(ctx, ToolSet, argsJSON(t, "hi"), provider.Caller{}); codeOf(err) != CodeNoSession {
		t.Fatalf("headless approval err = %v", err)
	}
	p = &Provider{be: &fakeBackend{}}
	if _, err := p.Approval(ctx, ToolSet, argsJSON(t, ""), provider.Caller{}); codeOf(err) != CodeTextEmpty {
		t.Fatalf("empty approval err = %v", err)
	}
	if _, err := p.Approval(ctx, "clipboard_get", argsJSON(t, "x"), provider.Caller{}); err == nil {
		t.Fatal("there is no clipboard_get")
	}
}

func TestCallWritesTextAndNeverEchoesIt(t *testing.T) {
	be := &fakeBackend{}
	p := &Provider{be: be}
	text := "multi\nline ünïcode 日本 😀 secret-token-123\n"
	res, err := p.Call(context.Background(), ToolSet, argsJSON(t, text), provider.Caller{})
	if err != nil || res.IsError {
		t.Fatalf("call = %v, %v", res, err)
	}
	if len(be.got) != 1 || be.got[0] != text {
		t.Fatalf("backend got %q", be.got)
	}
	serialized, _ := json.Marshal(res)
	assertNoFragments(t, "serialized result", string(serialized), text)
	if strings.Contains(string(serialized), "sha256") {
		t.Fatalf("result carries a digest: %s", serialized)
	}
	var out struct {
		Status     string
		Method     string
		Bytes      int
		Characters int
		Lines      int
	}
	if err := json.Unmarshal(res.StructuredContent.(json.RawMessage), &out); err != nil {
		t.Fatal(err)
	}
	st := statsOf(text)
	if out.Status != "set" || out.Method != "fake" || out.Bytes != len(text) || out.Characters != 41 ||
		out.Lines != 3 {
		t.Fatalf("result = %+v (stats %+v)", out, st)
	}
}

func TestCallFailuresAreHonestAndTextFree(t *testing.T) {
	ctx := context.Background()
	text := "secret-token-123"
	for _, tc := range []struct {
		name string
		be   *fakeBackend
		raw  json.RawMessage
		code string
	}{
		{"headless", &fakeBackend{checkErr: errf(CodeNoSession, "no session")}, argsJSON(t, text), CodeNoSession},
		{"coded backend failure", &fakeBackend{setErr: errf(CodeBusy, "busy")}, argsJSON(t, text), CodeBusy},
		{"uncoded backend failure", &fakeBackend{setErr: errors.New("wrote " + text + " badly")}, argsJSON(t, text), CodeFailed},
		{"empty text", &fakeBackend{}, argsJSON(t, ""), CodeTextEmpty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := (&Provider{be: tc.be}).Call(ctx, ToolSet, tc.raw, provider.Caller{})
			if err != nil || !res.IsError {
				t.Fatalf("want a tool error, got %v, %v", res, err)
			}
			if strings.Contains(resultText(res), text) {
				t.Fatalf("error carries text: %s", resultText(res))
			}
			sc, _ := res.StructuredContent.(map[string]any)
			if sc["code"] != tc.code {
				t.Fatalf("structured = %v, want code %s", res.StructuredContent, tc.code)
			}
			if len(tc.be.got) != 0 {
				t.Fatal("clipboard written despite failure")
			}
		})
	}
}
