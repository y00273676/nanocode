package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// SafeRead 统一读取 UTF-8 文本文件。
func SafeRead(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", classifyFileError(path, err)
	}
	if !utf8.Valid(content) {
		return "", fmt.Errorf("decoding UTF-8 file %s: invalid UTF-8", path)
	}
	return normalizeNewlines(string(content)), nil
}

// SafeReadLines 统一读取文件行并保留换行符。
func SafeReadLines(path string) ([]string, error) {
	content, err := SafeRead(path)
	if err != nil {
		return nil, err
	}
	if content == "" {
		return []string{}, nil
	}

	parts := strings.SplitAfter(content, "\n")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts, nil
}

// SafeWrite 原子写入文本，覆盖时保留原文件权限。
func SafeWrite(path, content string) error {
	originalPath := path
	if linkInfo, linkErr := os.Lstat(path); linkErr == nil && linkInfo.Mode()&os.ModeSymlink != 0 {
		resolved, resolveErr := canonicalPath(path)
		if resolveErr != nil {
			return classifyFileError(originalPath, resolveErr)
		}
		path = resolved
	}
	info, err := os.Stat(path)
	switch {
	case err == nil:
		if info.IsDir() {
			return invalidPathError(originalPath)
		}
		file, openErr := os.OpenFile(path, os.O_WRONLY, 0)
		if openErr != nil {
			return classifyFileError(originalPath, openErr)
		}
		if closeErr := file.Close(); closeErr != nil {
			return closeErr
		}
	case errors.Is(err, fs.ErrNotExist):
		info = nil
	case err != nil:
		return classifyFileError(originalPath, err)
	}

	dir := filepath.Dir(path)
	temp, err := createAtomicTemp(dir, ".nanocode-write-")
	if err != nil {
		return classifyFileError(originalPath, err)
	}
	tempPath := temp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tempPath)
		}
	}()

	if info != nil {
		if err := temp.Chmod(info.Mode().Perm()); err != nil {
			_ = temp.Close()
			return classifyFileError(originalPath, err)
		}
	}
	if _, err := temp.WriteString(content); err != nil {
		_ = temp.Close()
		return classifyFileError(originalPath, err)
	}
	if err := temp.Close(); err != nil {
		return classifyFileError(originalPath, err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return classifyFileError(originalPath, err)
	}
	committed = true
	return nil
}

// SafeAppend 以追加模式写入文本。
func SafeAppend(path, content string) error {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return classifyFileError(path, err)
	}
	if _, err := file.WriteString(content); err != nil {
		_ = file.Close()
		return classifyFileError(path, err)
	}
	if err := file.Close(); err != nil {
		return classifyFileError(path, err)
	}
	return nil
}

func createAtomicTemp(dir, prefix string) (*os.File, error) {
	for range 100 {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, err
		}
		path := filepath.Join(dir, prefix+hex.EncodeToString(suffix[:]))
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return file, err
	}
	return nil, errors.New("unable to create unique temporary file")
}

func normalizeNewlines(content string) string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	return strings.ReplaceAll(content, "\r", "\n")
}

func classifyFileError(path string, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return NewToolError("file not found: "+path, ErrorType("not_found"), "")
	case errors.Is(err, fs.ErrPermission):
		return NewToolError("permission denied: "+path, ErrorType("permission_denied"), "")
	case errors.Is(err, fs.ErrInvalid), errors.Is(err, fs.ErrExist), isDirectoryError(err):
		return invalidPathError(path)
	default:
		return err
	}
}

func isDirectoryError(err error) bool {
	var pathErr *os.PathError
	return errors.As(err, &pathErr) && pathErr.Err != nil && strings.Contains(pathErr.Err.Error(), "is a directory")
}

func invalidPathError(path string) error {
	return NewToolError("is a directory: "+path, ErrorType("invalid_path"), "")
}
