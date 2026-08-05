package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSafeRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "text.txt")
	if err := os.WriteFile(path, []byte("one\r\ntwo\rlast"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		path     string
		want     string
		wantType ErrorType
	}{
		{name: "text mode normalizes newlines", path: path, want: "one\ntwo\nlast"},
		{name: "missing", path: filepath.Join(dir, "missing"), wantType: "not_found"},
		{name: "directory", path: dir, wantType: "invalid_path"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := SafeRead(test.path)
			if test.wantType == "" {
				if err != nil {
					t.Fatalf("SafeRead() error = %v", err)
				}
				if got != test.want {
					t.Fatalf("SafeRead() = %q, want %q", got, test.want)
				}
				return
			}
			assertToolErrorType(t, err, test.wantType)
		})
	}
}

func TestSafeReadRejectsInvalidUTF8(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid.txt")
	if err := os.WriteFile(path, []byte{'o', 'k', 0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	content, err := SafeRead(path)
	if err == nil || content != "" || !strings.Contains(err.Error(), "invalid UTF-8") {
		t.Fatalf("SafeRead() = %q, %v", content, err)
	}
}

func TestSafeReadLines(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{name: "empty", content: "", want: []string{}},
		{name: "trailing newline", content: "a\nb\n", want: []string{"a\n", "b\n"}},
		{name: "last line without newline", content: "a\nb", want: []string{"a\n", "b"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "lines.txt")
			if err := os.WriteFile(path, []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := SafeReadLines(path)
			if err != nil {
				t.Fatalf("SafeReadLines() error = %v", err)
			}
			if len(got) != len(test.want) {
				t.Fatalf("SafeReadLines() = %#v, want %#v", got, test.want)
			}
			for i := range got {
				if got[i] != test.want[i] {
					t.Fatalf("SafeReadLines()[%d] = %q, want %q", i, got[i], test.want[i])
				}
			}
		})
	}
}

func TestSafeWrite(t *testing.T) {
	t.Run("new file uses process creation permissions", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "new.txt")
		if err := SafeWrite(path, "new\n"); err != nil {
			t.Fatalf("SafeWrite() error = %v", err)
		}
		assertFileContent(t, path, "new\n")
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o600 != 0o600 || info.Mode().Perm()&0o111 != 0 {
			t.Fatalf("new file permissions = %o", info.Mode().Perm())
		}
	})

	t.Run("existing permissions are preserved", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "existing.txt")
		if err := os.WriteFile(path, []byte("old"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := SafeWrite(path, "new"); err != nil {
			t.Fatalf("SafeWrite() error = %v", err)
		}
		assertFileContent(t, path, "new")
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o640 {
			t.Fatalf("existing file permissions = %o, want 640", got)
		}
	})

	t.Run("directory is structured error", func(t *testing.T) {
		err := SafeWrite(t.TempDir(), "content")
		assertToolErrorType(t, err, "invalid_path")
	})

	t.Run("rename failure removes temporary file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "target")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		err := SafeWrite(path, "content")
		assertToolErrorType(t, err, "invalid_path")
		matches, globErr := filepath.Glob(filepath.Join(dir, ".nanocode-write-*"))
		if globErr != nil {
			t.Fatal(globErr)
		}
		if len(matches) != 0 {
			t.Fatalf("temporary files remain: %v", matches)
		}
	})
}

func TestSafeAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	tests := []struct {
		name    string
		content string
	}{
		{name: "create", content: "one\n"},
		{name: "append", content: "two\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := SafeAppend(path, test.content); err != nil {
				t.Fatalf("SafeAppend() error = %v", err)
			}
		})
	}
	assertFileContent(t, path, "one\ntwo\n")
}

func TestSafeWritePreservesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	link := filepath.Join(dir, "link.txt")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := SafeWrite(link, "new"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("SafeWrite replaced the symlink")
	}
	assertFileContent(t, target, "new")
}

func assertToolErrorType(t *testing.T, err error, want ErrorType) {
	t.Helper()
	var toolErr *ToolError
	if !errors.As(err, &toolErr) {
		t.Fatalf("error = %v, want *ToolError", err)
	}
	if toolErr.Type != want {
		t.Fatalf("error type = %q, want %q", toolErr.Type, want)
	}
}

func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("file content = %q, want %q", got, want)
	}
}
