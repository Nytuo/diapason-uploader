package legacy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRename(t *testing.T) {
	dir := t.TempDir()
	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(dir, name))
		return string(data)
	}
	if err := Rename(dir, "old", "new"); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "old"), []byte("kept"), 0o600)
	if err := Rename(dir, "old", "new"); err != nil || read("new") != "kept" {
		t.Fatalf("not carried over: %v", err)
	}
	_ = os.WriteFile(filepath.Join(dir, "old"), []byte("stale"), 0o600)
	if err := Rename(dir, "old", "new"); err != nil || read("new") != "kept" {
		t.Fatalf("newer state was overwritten: %v", err)
	}
}
