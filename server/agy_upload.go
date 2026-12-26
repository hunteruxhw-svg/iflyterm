package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxImageUploadBytes    = 15 << 20 // 15 MiB per uploaded image
	maxUploadsTotalBytes   = 200 << 20
	maxUploadsRetentionAge = 14 * 24 * time.Hour
	uploadPruneIntervalSec = 300
)

var lastUploadPruneUnix int64

// uploadsRootDirPath returns the configured uploads directory path without side effects.
func uploadsRootDirPath() string {
	if envDir := strings.TrimSpace(os.Getenv("IFLYTERM_UPLOADS_DIR")); envDir != "" {
		return envDir
	}
	base, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "iflyterm-uploads")
}

// uploadsRootDir ensures and returns a per-user directory outside stateRootDir() so uploaded
// chat images can be previewed via /api/agy/file without exposing secrets.
func uploadsRootDir() string {
	dir := uploadsRootDirPath()
	_ = os.MkdirAll(dir, 0700)
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dir, 0700)
	}
	return dir
}

func isAllowedImageExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return true
	default:
		return false
	}
}

// isUploadedImageFile reports whether canonicalPath is a regular allowed image file
// strictly located inside uploadsRootDirPath().
func isUploadedImageFile(canonicalPath string) bool {
	if strings.TrimSpace(canonicalPath) == "" || !isAllowedImageExt(canonicalPath) {
		return false
	}
	roots := expandPathWithSymlinks([]string{uploadsRootDirPath()})
	for _, r := range roots {
		if pathWithinDir(canonicalPath, r) {
			return true
		}
	}
	return false
}

// detectAllowedImageMIME inspects actual file magic bytes and strictly permits
// raster images (PNG, JPEG, WEBP, GIF). SVG/HTML/scripts are explicitly rejected.
func detectAllowedImageMIME(data []byte) (mimeType string, ext string, ok bool) {
	if len(data) < 8 {
		return "", "", false
	}
	// PNG: 89 50 4E 47 0D 0A 1A 0A
	if bytes.HasPrefix(data, []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}) {
		return "image/png", ".png", true
	}
	// JPEG: FF D8 FF
	if bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}) {
		return "image/jpeg", ".jpg", true
	}
	// GIF: GIF87a or GIF89a
	if bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")) {
		return "image/gif", ".gif", true
	}
	// WEBP: RIFF <4 bytes> WEBP
	if len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp", ".webp", true
	}
	return "", "", false
}

func readUploadedImagePayload(w http.ResponseWriter, r *http.Request) ([]byte, int, error) {
	// Allow multipart overhead on top of maxImageUploadBytes.
	r.Body = http.MaxBytesReader(w, r.Body, maxImageUploadBytes+(1<<20))

	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("图片超过最大限制 (%d MB)", maxImageUploadBytes/(1<<20))
			}
			return nil, http.StatusBadRequest, fmt.Errorf("解析上传表单失败: %w", err)
		}
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("图片超过最大限制 (%d MB)", maxImageUploadBytes/(1<<20))
				}
				return nil, http.StatusBadRequest, fmt.Errorf("读取上传分段失败: %w", err)
			}
			if part.FormName() != "file" && part.FormName() != "image" {
				_ = part.Close()
				continue
			}
			data, rerr := io.ReadAll(io.LimitReader(part, maxImageUploadBytes+1))
			_ = part.Close()
			if rerr != nil {
				var maxErr *http.MaxBytesError
				if errors.As(rerr, &maxErr) {
					return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("图片超过最大限制 (%d MB)", maxImageUploadBytes/(1<<20))
				}
				return nil, http.StatusBadRequest, fmt.Errorf("读取图片数据失败: %w", rerr)
			}
			if len(data) == 0 {
				return nil, http.StatusBadRequest, errors.New("上传图片为空")
			}
			if len(data) > maxImageUploadBytes {
				return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("图片超过最大限制 (%d MB)", maxImageUploadBytes/(1<<20))
			}
			return data, http.StatusOK, nil
		}
		return nil, http.StatusBadRequest, errors.New("缺少 file 字段")
	}

	data, err := io.ReadAll(io.LimitReader(r.Body, maxImageUploadBytes+1))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("图片超过最大限制 (%d MB)", maxImageUploadBytes/(1<<20))
		}
		return nil, http.StatusBadRequest, fmt.Errorf("读取请求体失败: %w", err)
	}
	if len(data) == 0 {
		return nil, http.StatusBadRequest, errors.New("上传图片为空")
	}
	if len(data) > maxImageUploadBytes {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("图片超过最大限制 (%d MB)", maxImageUploadBytes/(1<<20))
	}
	return data, http.StatusOK, nil
}

func saveUploadedImage(dir string, data []byte) (absPath string, fileName string, mimeType string, status int, err error) {
	mimeType, ext, ok := detectAllowedImageMIME(data)
	if !ok {
		return "", "", "", http.StatusUnsupportedMediaType, errors.New("仅支持 PNG、JPEG、WEBP、GIF 图片格式")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", "", http.StatusInternalServerError, fmt.Errorf("创建上传目录失败: %w", err)
	}
	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", "", "", http.StatusInternalServerError, fmt.Errorf("生成文件名失败: %w", err)
	}
	fileName = fmt.Sprintf("img_%s_%s%s", time.Now().Format("20060102_150405"), hex.EncodeToString(rnd[:]), ext)
	targetPath := filepath.Join(dir, fileName)
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return "", "", "", http.StatusInternalServerError, err
	}
	absDir, err := filepath.Abs(dir)
	if err != nil || !pathWithinDir(absTarget, absDir) {
		return "", "", "", http.StatusBadRequest, errors.New("非法上传路径")
	}
	if err := atomicWriteFile(absTarget, data); err != nil {
		return "", "", "", http.StatusInternalServerError, fmt.Errorf("保存图片失败: %w", err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(absTarget, 0600)
	}
	return absTarget, fileName, mimeType, http.StatusOK, nil
}

func maybePruneUploadsDir(dir string) {
	now := time.Now().Unix()
	prev := atomic.LoadInt64(&lastUploadPruneUnix)
	if now-prev < uploadPruneIntervalSec {
		return
	}
	if !atomic.CompareAndSwapInt64(&lastUploadPruneUnix, prev, now) {
		return
	}
	go pruneUploadsDir(dir, maxUploadsRetentionAge, maxUploadsTotalBytes)
}

func pruneUploadsDir(dir string, maxAge time.Duration, maxBytes int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type fileEntry struct {
		path    string
		size    int64
		modTime time.Time
	}
	cutoff := time.Now().Add(-maxAge)
	var kept []fileEntry
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		// Only prune managed uploaded images (`img_*.{png,jpg,jpeg,webp,gif}`); never touch
		// in-flight atomic temp files (`.tmp-*`) or unrelated user files in custom directories.
		name := e.Name()
		if !strings.HasPrefix(name, "img_") || !isAllowedImageExt(name) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		p := filepath.Join(dir, name)
		if maxAge > 0 && info.ModTime().Before(cutoff) {
			_ = os.Remove(p)
			continue
		}
		kept = append(kept, fileEntry{path: p, size: info.Size(), modTime: info.ModTime()})
		total += info.Size()
	}
	if maxBytes <= 0 || total <= maxBytes {
		return
	}
	// Delete oldest files first until within quota.
	sort.Slice(kept, func(i, j int) bool {
		return kept[i].modTime.Before(kept[j].modTime)
	})
	for _, f := range kept {
		if total <= maxBytes {
			break
		}
		if err := os.Remove(f.path); err == nil {
			total -= f.size
		}
	}
}

func handleAgyUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	data, status, err := readUploadedImagePayload(w, r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	root := uploadsRootDir()
	absPath, fileName, mimeType, saveStatus, err := saveUploadedImage(root, data)
	if err != nil {
		http.Error(w, err.Error(), saveStatus)
		return
	}
	maybePruneUploadsDir(root)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":   true,
		"path": absPath,
		"name": fileName,
		"size": len(data),
		"mime": mimeType,
	})
}
