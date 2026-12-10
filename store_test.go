package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreRequiresCurrentFormat(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"archived v7", `{"version":7}`, "不是当前格式"},
		{"archived v4", `{"version":4}`, "不是当前格式"},
		{"current version without format", `{"version":1}`, "不是当前插件格式"},
		{"unknown format", `{"format":"custom-header/v2","version":1}`, "不是当前插件格式"},
		{"missing version", `{"format":"custom-header/v1"}`, "缺少有效的数据版本"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeDocument([]byte(tc.raw)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("decode error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLoadDocumentKeepsRejectedArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.json")
	raw := []byte(`{"version":7,"records":{}}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDocument(path); err == nil {
		t.Fatal("archived data loaded")
	}
	saved, err := os.ReadFile(path)
	if err != nil || string(saved) != string(raw) {
		t.Fatal("rejected data was modified", err)
	}
}

func TestStoreRoundTripCurrentFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom-header.json")
	doc := emptyDocument()
	if err := saveDocument(path, doc, atomicWrite); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Format != storeFormat || loaded.Version != storeVersion {
		t.Fatalf("loaded format/version = %q/%d", loaded.Format, loaded.Version)
	}
}

func TestLoadDocumentRejectsNonRegularDataPath(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(target, []byte(`{"format":"custom-header/v1","version":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDocument(link); err == nil || !strings.Contains(err.Error(), "普通文件") {
		t.Fatalf("symlink accepted: %v", err)
	}
}
