package executor

import (
	"archive/tar"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteTarIncludesBaseDirectory(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "data")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "bind.tar")
	if err := writeTar(source, target); err != nil {
		t.Fatalf("tar: %v", err)
	}
	handle, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	reader := tar.NewReader(handle)
	found := false
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if header.Name == "data" && header.Typeflag == tar.TypeDir {
			found = true
		}
		if header.Name == "data/file.txt" {
			content, _ := io.ReadAll(reader)
			if string(content) != "hello" {
				t.Fatalf("content = %q", content)
			}
		}
	}
	if !found {
		t.Fatalf("archive must contain the top-level directory, as tar -C parent -cpf dir does")
	}
}
