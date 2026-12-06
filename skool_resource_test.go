package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSkoolClassroomFileReusesSavedPDFAfterResume(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	rel := filepath.Join("assets", id, "Example.pdf")
	path := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("%PDF-1.7\nfixture\n%%EOF\n"), 0644); err != nil {
		t.Fatal(err)
	}
	export := skoolLessonExport{dir: dir, previous: make(skoolFiles), files: make(skoolFiles)}
	if got := export.saveClassroomFile(id, "Example.PDF", "Example", "application/pdf"); got != filepath.ToSlash(rel) {
		t.Fatalf("reused path = %q", got)
	}
	if export.files[rel] == 0 {
		t.Fatal("valid native attachment was not added to the backup manifest")
	}
}

func TestSkoolManifestWithoutNativeResourcesNeedsRecheck(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "description.html"), []byte("lesson"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := skoolWriteFiles(dir, skoolFiles{"description.html": 6}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".complete"), []byte("skool-v2"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := skoolBackupStatus(dir); got != "partial" {
		t.Fatalf("legacy backup status = %q", got)
	}
}
