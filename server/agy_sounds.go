package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SoundClipItem describes one playable audio file inside an OpenPeon / CESP sound pack.
type SoundClipItem struct {
	File  string `json:"file"`
	Label string `json:"label,omitempty"`
}

// SoundPackItem describes an installed CESP sound pack exposed to mobile clients.
type SoundPackItem struct {
	Name        string                     `json:"name"`
	DisplayName string                     `json:"display_name"`
	Language    string                     `json:"language,omitempty"`
	Categories  map[string][]SoundClipItem `json:"categories"`
}

// SoundPacksResponse is returned by GET /api/agy/sound-packs.
type SoundPacksResponse struct {
	Available   bool            `json:"available"`
	DefaultPack string          `json:"default_pack,omitempty"`
	Packs       []SoundPackItem `json:"packs"`
}

const (
	maxSoundPacks       = 64
	maxSoundClipsPerCat = 64
	maxSoundManifestLen = 256 * 1024
	maxSoundFileBytes   = 2 * 1024 * 1024
)

var (
	soundPackNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	coreSoundCats   = []string{
		"task.complete",
		"input.required",
		"task.error",
		"task.acknowledge",
	}
	allowedSoundExtMime = map[string]string{
		".mp3":  "audio/mpeg",
		".wav":  "audio/wav",
		".ogg":  "audio/ogg",
		".m4a":  "audio/mp4",
		".flac": "audio/flac",
	}
)

type cachedSoundCatalog struct {
	resp      SoundPacksResponse
	packDirs  map[string]string // lower(packName) -> canonical pack dir path
	fetchedAt time.Time
}

type soundPackStore struct {
	mu              sync.RWMutex
	refreshMu       sync.Mutex
	cache           cachedSoundCatalog
	lastMissRefresh time.Time
}

func newSoundPackStore() *soundPackStore {
	return &soundPackStore{}
}

func cloneSoundPacksResponse(src SoundPacksResponse) SoundPacksResponse {
	out := SoundPacksResponse{
		Available:   src.Available,
		DefaultPack: src.DefaultPack,
		Packs:       make([]SoundPackItem, len(src.Packs)),
	}
	for i, p := range src.Packs {
		cats := make(map[string][]SoundClipItem, len(p.Categories))
		for k, list := range p.Categories {
			cp := make([]SoundClipItem, len(list))
			copy(cp, list)
			cats[k] = cp
		}
		out.Packs[i] = SoundPackItem{
			Name:        p.Name,
			DisplayName: p.DisplayName,
			Language:    p.Language,
			Categories:  cats,
		}
	}
	return out
}

func discoverSoundBaseDirs() []string {
	var dirs []string
	seen := make(map[string]bool)
	addDir := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		cleaned := filepath.Clean(d)
		fi, err := os.Stat(cleaned)
		if err != nil || !fi.IsDir() {
			return
		}
		key := strings.ToLower(cleaned)
		if seen[key] {
			return
		}
		seen[key] = true
		dirs = append(dirs, cleaned)
	}

	if envDir := strings.TrimSpace(os.Getenv("IFLYTERM_PEON_DIR")); envDir != "" {
		addDir(filepath.FromSlash(envDir))
	}
	if claudeCfg := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); claudeCfg != "" {
		addDir(filepath.Join(filepath.FromSlash(claudeCfg), "hooks", "peon-ping"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		addDir(filepath.Join(home, ".claude", "hooks", "peon-ping"))
		addDir(filepath.Join(home, ".openpeon"))
	}
	return dirs
}

func readDefaultSoundPack(baseDirs []string) string {
	for _, base := range baseDirs {
		raw, err := readSmallTextFile(filepath.Join(base, "config.json"), 64*1024)
		if err != nil {
			continue
		}
		var cfg struct {
			DefaultPack string `json:"default_pack"`
			ActivePack  string `json:"active_pack"`
		}
		if json.Unmarshal([]byte(raw), &cfg) != nil {
			continue
		}
		cand := strings.TrimSpace(cfg.DefaultPack)
		if cand == "" {
			cand = strings.TrimSpace(cfg.ActivePack)
		}
		if soundPackNameRe.MatchString(cand) {
			return cand
		}
	}
	return ""
}

func sanitizeRelativeSoundFile(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, `\`, `/`))
	if s == "" || strings.HasPrefix(s, "/") || strings.Contains(s, ":") {
		return ""
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return ""
	}
	ext := strings.ToLower(path.Ext(cleaned))
	if _, ok := allowedSoundExtMime[ext]; !ok {
		return ""
	}
	return cleaned
}

func resolveSoundFileInPack(packRoot, relFile string) (string, string, error) {
	cleanRel := sanitizeRelativeSoundFile(relFile)
	if cleanRel == "" {
		return "", "", os.ErrPermission
	}
	realRoot, err := filepath.EvalSymlinks(packRoot)
	if err != nil {
		return "", "", err
	}
	candidate := filepath.Join(realRoot, filepath.FromSlash(cleanRel))
	realPath, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", "", err
	}
	relCheck, err := filepath.Rel(realRoot, realPath)
	if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
		return "", "", os.ErrPermission
	}
	fi, err := os.Stat(realPath)
	if err != nil || !fi.Mode().IsRegular() {
		return "", "", os.ErrNotExist
	}
	if fi.Size() <= 0 || fi.Size() > maxSoundFileBytes {
		return "", "", os.ErrInvalid
	}
	ext := strings.ToLower(filepath.Ext(realPath))
	mime, ok := allowedSoundExtMime[ext]
	if !ok {
		return "", "", os.ErrPermission
	}
	return realPath, mime, nil
}

type cespManifest struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Language    string `json:"language"`
	Categories  map[string]struct {
		Sounds []struct {
			File  string `json:"file"`
			Label string `json:"label"`
		} `json:"sounds"`
	} `json:"categories"`
}

func loadSoundPackFromDir(packName, packDir string) (SoundPackItem, bool) {
	realRoot, err := filepath.EvalSymlinks(packDir)
	if err != nil {
		return SoundPackItem{}, false
	}
	var raw string
	var readErr error
	for _, mf := range []string{"openpeon.json", "manifest.json"} {
		cand := filepath.Join(realRoot, mf)
		realManifest, serr := filepath.EvalSymlinks(cand)
		if serr != nil {
			readErr = serr
			continue
		}
		relCheck, rerr := filepath.Rel(realRoot, realManifest)
		if rerr != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
			readErr = os.ErrPermission
			continue
		}
		raw, readErr = readSmallTextFile(realManifest, maxSoundManifestLen)
		if readErr == nil {
			break
		}
	}
	if readErr != nil {
		return SoundPackItem{}, false
	}
	var mf cespManifest
	if json.Unmarshal([]byte(raw), &mf) != nil {
		return SoundPackItem{}, false
	}

	cats := make(map[string][]SoundClipItem)
	totalClips := 0
	for _, catName := range coreSoundCats {
		cEntry, ok := mf.Categories[catName]
		if !ok || len(cEntry.Sounds) == 0 {
			continue
		}
		var clips []SoundClipItem
		seenFile := make(map[string]bool)
		for _, snd := range cEntry.Sounds {
			if len(clips) >= maxSoundClipsPerCat {
				break
			}
			rel := sanitizeRelativeSoundFile(snd.File)
			if rel == "" {
				continue
			}
			key := strings.ToLower(rel)
			if seenFile[key] {
				continue
			}
			if _, _, rerr := resolveSoundFileInPack(realRoot, rel); rerr != nil {
				continue
			}
			seenFile[key] = true
			clips = append(clips, SoundClipItem{
				File:  rel,
				Label: truncateRunes(strings.TrimSpace(snd.Label), 80),
			})
		}
		if len(clips) > 0 {
			cats[catName] = clips
			totalClips += len(clips)
		}
	}
	if totalClips == 0 {
		return SoundPackItem{}, false
	}

	displayName := strings.TrimSpace(mf.DisplayName)
	if displayName == "" {
		displayName = packName
	}
	return SoundPackItem{
		Name:        packName,
		DisplayName: truncateRunes(displayName, 64),
		Language:    truncateRunes(strings.TrimSpace(mf.Language), 16),
		Categories:  cats,
	}, true
}

func buildSoundCatalog() (SoundPacksResponse, map[string]string) {
	baseDirs := discoverSoundBaseDirs()
	defaultPack := readDefaultSoundPack(baseDirs)

	packDirs := make(map[string]string)
	var packs []SoundPackItem
	seen := make(map[string]bool)

	for _, base := range baseDirs {
		packsRoot := filepath.Join(base, "packs")
		entries, err := os.ReadDir(packsRoot)
		if err != nil {
			continue
		}
		for idx, de := range entries {
			if len(packs) >= maxSoundPacks || idx >= 256 {
				break
			}
			name := strings.TrimSpace(de.Name())
			if !soundPackNameRe.MatchString(name) {
				continue
			}
			key := strings.ToLower(name)
			if seen[key] {
				continue
			}
			dir := filepath.Join(packsRoot, name)
			fi, err := os.Stat(dir)
			if err != nil || !fi.IsDir() {
				continue
			}
			item, ok := loadSoundPackFromDir(name, dir)
			if !ok {
				continue
			}
			seen[key] = true
			packDirs[key] = dir
			packs = append(packs, item)
		}
	}

	sort.Slice(packs, func(i, j int) bool {
		return strings.ToLower(packs[i].Name) < strings.ToLower(packs[j].Name)
	})
	if packs == nil {
		packs = []SoundPackItem{}
	}
	if defaultPack != "" && !seen[strings.ToLower(defaultPack)] {
		defaultPack = ""
	}
	if defaultPack == "" && len(packs) > 0 {
		defaultPack = packs[0].Name
	}
	return SoundPacksResponse{
		Available:   len(packs) > 0,
		DefaultPack: defaultPack,
		Packs:       packs,
	}, packDirs
}

func (s *soundPackStore) list(forceRefresh bool) SoundPacksResponse {
	if !forceRefresh {
		s.mu.RLock()
		if !s.cache.fetchedAt.IsZero() && time.Since(s.cache.fetchedAt) < 30*time.Second {
			cp := cloneSoundPacksResponse(s.cache.resp)
			s.mu.RUnlock()
			return cp
		}
		s.mu.RUnlock()
	}

	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	if !forceRefresh {
		s.mu.RLock()
		if !s.cache.fetchedAt.IsZero() && time.Since(s.cache.fetchedAt) < 30*time.Second {
			cp := cloneSoundPacksResponse(s.cache.resp)
			s.mu.RUnlock()
			return cp
		}
		s.mu.RUnlock()
	}

	resp, dirs := buildSoundCatalog()
	s.mu.Lock()
	s.cache = cachedSoundCatalog{
		resp:      resp,
		packDirs:  dirs,
		fetchedAt: time.Now(),
	}
	s.mu.Unlock()
	return cloneSoundPacksResponse(resp)
}

func (s *soundPackStore) resolveFile(packName, relFile string) (string, string, error) {
	packName = strings.TrimSpace(packName)
	if !soundPackNameRe.MatchString(packName) {
		return "", "", os.ErrPermission
	}
	key := strings.ToLower(packName)

	s.mu.RLock()
	dir := s.cache.packDirs[key]
	stale := s.cache.fetchedAt.IsZero() || time.Since(s.cache.fetchedAt) > 60*time.Second
	canMissRefresh := dir == "" && (s.lastMissRefresh.IsZero() || time.Since(s.lastMissRefresh) > 10*time.Second)
	s.mu.RUnlock()

	if stale || canMissRefresh {
		if canMissRefresh && !stale {
			s.mu.Lock()
			s.lastMissRefresh = time.Now()
			s.mu.Unlock()
		}
		_ = s.list(true)
		s.mu.RLock()
		dir = s.cache.packDirs[key]
		s.mu.RUnlock()
	}
	if dir == "" {
		return "", "", os.ErrNotExist
	}
	return resolveSoundFileInPack(dir, relFile)
}

func serveSoundFileHTTP(w http.ResponseWriter, r *http.Request, store *soundPackStore) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	packName := strings.TrimSpace(r.URL.Query().Get("pack"))
	relFile := strings.TrimSpace(r.URL.Query().Get("file"))
	realPath, mime, err := store.resolveFile(packName, relFile)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "sound file not found", http.StatusNotFound)
			return
		}
		http.Error(w, "invalid sound file request", http.StatusBadRequest)
		return
	}
	f, err := os.Open(realPath)
	if err != nil {
		http.Error(w, "failed to open sound file", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > maxSoundFileBytes {
		http.Error(w, "invalid sound file", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", mime)
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.Copy(w, io.LimitReader(f, maxSoundFileBytes))
}
