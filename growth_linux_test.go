package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKernelCopyLimit(t *testing.T) {
	dir := t.TempDir()
	src, err := os.Create(filepath.Join(dir, "source"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	const size = 33 << 20
	if err = src.Truncate(size); err != nil {
		t.Fatal(err)
	}
	dst, err := os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	var copied int64
	used, err := kernelCopy(dst, src, size, func(n int64) error {
		copied += n
		return src.Truncate(size + 1)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !used {
		t.Skip("copy_file_range unavailable")
	}
	if copied != size {
		t.Fatalf("grew beyond planned size: %d", copied)
	}
}
