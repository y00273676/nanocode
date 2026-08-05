// Command releasepack creates a byte-reproducible nanocode release archive.
package main

import (
	"archive/tar"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

var releaseFiles = []string{"CHANGELOG.md", "LICENSE", "README.md", "nanocode"}

func main() {
	output := flag.String("output", "", "archive output path")
	root := flag.String("root", "", "archive top-level directory")
	stage := flag.String("stage", "", "directory containing release files")
	epoch := flag.Int64("epoch", 0, "SOURCE_DATE_EPOCH")
	flag.Parse()
	if *output == "" || *root == "" || *stage == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: releasepack -output FILE -root NAME -stage DIR [-epoch UNIX]")
		os.Exit(2)
	}
	if err := packageRelease(*output, *root, *stage, time.Unix(*epoch, 0).UTC()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func packageRelease(output, root, stage string, modified time.Time) (returnErr error) {
	entries, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			return fmt.Errorf("release stage contains directory %s", entry.Name())
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	if fmt.Sprint(names) != fmt.Sprint(releaseFiles) {
		return fmt.Errorf("release stage files = %v, want %v", names, releaseFiles)
	}

	file, err := os.Create(output)
	if err != nil {
		return err
	}
	defer func() {
		if err := file.Close(); returnErr == nil && err != nil {
			returnErr = err
		}
	}()
	compressed, err := gzip.NewWriterLevel(file, gzip.BestCompression)
	if err != nil {
		return err
	}
	compressed.Header.ModTime = modified
	compressed.Header.OS = 255
	archive := tar.NewWriter(compressed)
	closeWriters := func() error {
		if err := archive.Close(); err != nil {
			return err
		}
		return compressed.Close()
	}

	if err := archive.WriteHeader(&tar.Header{Name: root + "/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: modified, Format: tar.FormatUSTAR}); err != nil {
		return err
	}
	for _, name := range releaseFiles {
		path := filepath.Join(stage, name)
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("release file %s is not regular: %w", name, err)
		}
		mode := int64(0o644)
		if name == "nanocode" {
			mode = 0o755
		}
		header := &tar.Header{Name: root + "/" + name, Typeflag: tar.TypeReg, Mode: mode, Size: info.Size(), ModTime: modified, Format: tar.FormatUSTAR}
		if err := archive.WriteHeader(header); err != nil {
			return err
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(archive, input)
		closeErr := input.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return closeWriters()
}
