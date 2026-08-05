package main

import (
	"errors"
	"testing"
)

func TestApplyUnifiedPatch(t *testing.T) {
	tests := []struct {
		name    string
		content string
		patch   string
		want    string
		wantErr string
	}{
		{
			name:    "replace line",
			content: "hello\nworld\n",
			patch:   "@@ -1,2 +1,2 @@\n hello\n-world\n+earth\n",
			want:    "hello\nearth\n",
		},
		{name: "empty patch", content: "a\n", patch: "\n", wantErr: "empty patch"},
		{name: "context mismatch", content: "a\n", patch: "@@ -1 +1 @@\n b", wantErr: "context mismatch at line 1"},
		{name: "without trailing newline", content: "a", patch: "@@ -1 +1 @@\n-a\n+b", want: "b"},
		{name: "delete trailing line", content: "a\n", patch: "@@ -1 +0,0 @@\n-a", want: "\n"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ApplyUnifiedPatch(test.content, test.patch)
			if test.wantErr != "" {
				var toolErr *ToolError
				if !errors.As(err, &toolErr) || toolErr.Error() != test.wantErr {
					t.Fatalf("ApplyUnifiedPatch() error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ApplyUnifiedPatch() error = %v", err)
			}
			if got != test.want {
				t.Fatalf("ApplyUnifiedPatch() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestUnifiedDiff(t *testing.T) {
	tests := []struct {
		name          string
		before, after string
		path          string
		want          string
	}{
		{name: "no changes", before: "a\n", after: "a\n", path: "f.txt", want: "(no changes)"},
		{name: "replace", before: "a\n", after: "b\n", path: "f.txt", want: "--- a/f.txt\n+++ b/f.txt\n@@ -1 +1 @@\n-a\n+b"},
		{name: "create", after: "a\n", path: "f.txt", want: "--- a/f.txt\n+++ b/f.txt\n@@ -0,0 +1 @@\n+a"},
		{
			name:   "separated groups",
			before: "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n",
			after:  "A\nb\nc\nd\ne\nf\ng\nh\ni\nJ\n",
			path:   "f.txt",
			want:   "--- a/f.txt\n+++ b/f.txt\n@@ -1,4 +1,4 @@\n-a\n+A\n b\n c\n d\n@@ -7,4 +7,4 @@\n g\n h\n i\n-j\n+J",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := UnifiedDiff(test.before, test.after, test.path); got != test.want {
				t.Fatalf("UnifiedDiff() =\n%s\nwant:\n%s", got, test.want)
			}
		})
	}
}

func TestUnifiedDiffNewFileRoundTrip(t *testing.T) {
	patch := UnifiedDiff("", "a\n", "new.txt")
	got, err := ApplyUnifiedPatch("", patch)
	if err != nil {
		t.Fatalf("ApplyUnifiedPatch() error = %v\npatch:\n%s", err, patch)
	}
	if got != "a\n" {
		t.Fatalf("round trip = %q, want %q", got, "a\n")
	}
}
