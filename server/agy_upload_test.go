package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func minimalPNGBytes() []byte {
	return []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
	}
}

func TestDetectAllowedImageMIME(t *testing.T) {
	cases := []struct {
		name     string
		data     []byte
		wantMIME string
		wantExt  string
		wantOK   bool
	}{
		{"png", minimalPNGBytes(), "image/png", ".png", true},
		{"jpeg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 0x4A, 0x46}, "image/jpeg", ".jpg", true},
		{"gif", []byte("GIF89a\x01\x00\x01\x00"), "image/gif", ".gif", true},
		{"webp", []byte("RIFF\x12\x00\x00\x00WEBPextra"), "image/webp", ".webp", true},
		{"svg rejected", []byte("<svg xmlns='http://www.w3.org/2000/svg'></svg>"), "", "", false},
		{"html rejected", []byte("<html><script>alert(1)</script></html>"), "", "", false},
		{"short rejected", []byte{0x89, 0x50}, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, ext, ok := detectAllowedImageMIME(tc.data)
			if ok != tc.wantOK || m != tc.wantMIME || ext != tc.wantExt {
				t.Fatalf("got (%q, %q, %v), want (%q, %q, %v)", m, ext, ok, tc.wantMIME, tc.wantExt, tc.wantOK)
			}
		})
	}
}

func TestHandleAgyUploadMultipartAndAllowlist(t *testing.T) {
	tmp := t.TempDir()
	uploadDir := filepath.Join(tmp, "uploads")
	otherDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(otherDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IFLYTERM_UPLOADS_DIR", uploadDir)
	t.Setenv("IFLYTERM_ALLOWED_FILE_ROOTS", otherDir)

	// Upload multipart PNG with traversal filename (must be ignored).
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "../../evil.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(minimalPNGBytes()); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/agy/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	handleAgyUpload(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK   bool   `json:"ok"`
		Path string `json:"path"`
		Name string `json:"name"`
		Size int    `json:"size"`
		MIME string `json:"mime"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if !resp.OK || resp.MIME != "image/png" || !strings.HasSuffix(resp.Name, ".png") {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	if !pathWithinDir(resp.Path, uploadDir) {
		t.Fatalf("saved path escaped upload dir: %q not in %q", resp.Path, uploadDir)
	}
	if _, err := os.Stat(resp.Path); err != nil {
		t.Fatalf("uploaded file missing on disk: %v", err)
	}
	// Uploaded image must remain downloadable for thumbnail preview even when ALLOWED_FILE_ROOTS is set.
	if isBlockedDownloadFile(resp.Path) {
		t.Fatalf("uploaded image %q should not be blocked by isBlockedDownloadFile", resp.Path)
	}
}

func TestHandleAgyUploadRejectsInvalidType(t *testing.T) {
	t.Setenv("IFLYTERM_UPLOADS_DIR", t.TempDir())
	req := httptest.NewRequest(http.MethodPost, "/api/agy/upload", strings.NewReader("<svg>xss</svg>"))
	req.Header.Set("Content-Type", "image/svg+xml")
	rec := httptest.NewRecorder()
	handleAgyUpload(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPruneUploadsDir(t *testing.T) {
	dir := t.TempDir()
	oldFile := filepath.Join(dir, "img_old.png")
	f1 := filepath.Join(dir, "img_1.png")
	f2 := filepath.Join(dir, "img_2.png")
	tmpInFlight := filepath.Join(dir, ".tmp-relay-12345")
	unrelated := filepath.Join(dir, "keep_me.txt")

	if err := os.WriteFile(oldFile, bytes.Repeat([]byte("a"), 100), 0600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(oldFile, oldTime, oldTime)

	if err := os.WriteFile(tmpInFlight, bytes.Repeat([]byte("t"), 100), 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(tmpInFlight, oldTime, oldTime)

	if err := os.WriteFile(unrelated, bytes.Repeat([]byte("u"), 100), 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(unrelated, oldTime, oldTime)

	if err := os.WriteFile(f1, bytes.Repeat([]byte("b"), 100), 0600); err != nil {
		t.Fatal(err)
	}
	t1 := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(f1, t1, t1)

	if err := os.WriteFile(f2, bytes.Repeat([]byte("c"), 100), 0600); err != nil {
		t.Fatal(err)
	}

	pruneUploadsDir(dir, 24*time.Hour, 150)

	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected expired file to be pruned")
	}
	if _, err := os.Stat(f1); !os.IsNotExist(err) {
		t.Fatalf("expected oldest file exceeding quota to be pruned")
	}
	if _, err := os.Stat(f2); err != nil {
		t.Fatalf("expected newest file within quota to remain: %v", err)
	}
	if _, err := os.Stat(tmpInFlight); err != nil {
		t.Fatalf("expected in-flight temp file to be preserved: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("expected unrelated user file to be preserved: %v", err)
	}
}
