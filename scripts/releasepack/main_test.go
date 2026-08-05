package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPackageReleaseIsReproducibleAndRejectsExtraFiles(t *testing.T) {
	stage := t.TempDir()
	for _, name := range releaseFiles {
		mode := os.FileMode(0o644)
		if name == "nanocode" {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(stage, name), []byte("content:"+name), mode); err != nil {
			t.Fatal(err)
		}
	}
	epoch := time.Unix(1_700_000_000, 0).UTC()
	first := filepath.Join(t.TempDir(), "first.tar.gz")
	second := filepath.Join(t.TempDir(), "second.tar.gz")
	if err := packageRelease(first, "nanocode_1.0.0_linux_amd64", stage, epoch); err != nil {
		t.Fatal(err)
	}
	if err := packageRelease(second, "nanocode_1.0.0_linux_amd64", stage, epoch); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadFile(first)
	right, _ := os.ReadFile(second)
	if !bytes.Equal(left, right) {
		t.Fatal("identical release inputs produced different archives")
	}
	if err := os.WriteFile(filepath.Join(stage, "legacy.py"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := packageRelease(filepath.Join(t.TempDir(), "bad.tar.gz"), "nanocode_1.0.0_linux_amd64", stage, epoch); err == nil {
		t.Fatal("release stage with an extra Python file was accepted")
	}
}
