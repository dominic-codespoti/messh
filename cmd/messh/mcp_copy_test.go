package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCallMeshCopyReturnsDownloadReceipt(t *testing.T) {
	_, paths := startTestNode(t, "laptop")
	if err := os.WriteFile(filepath.Join(paths.Root, "ws", "input.txt"), []byte("test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, res, stderr := runJSON(t, []string{"call", "mesh_copy", `{"from":"ws/input.txt","to":"ws/inbox/result.txt"}`, "--state", paths.Root})
	if code != exitOK {
		t.Fatalf("mesh_copy: exit %d: %s", code, stderr)
	}
	receipt, ok := res["structured_content"].(map[string]any)
	if !ok || receipt["dest_ref"] != "ws/inbox/result.txt" || receipt["sha256"] != "f2ca1bb6c7e907d06dafe4687e579fce76b37e4e93b7605022da52e6ccc26fd2" {
		t.Fatalf("unusable receipt: %v", res)
	}
	if got, err := os.ReadFile(filepath.Join(paths.Root, "ws", "inbox", "result.txt")); err != nil || string(got) != "test\n" {
		t.Fatalf("destination: %q, err=%v", got, err)
	}
}
