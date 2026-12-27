package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCompleteHostPathDirsFilesAndSecurity(t *testing.T) {
	tmp := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmp, "alpha_dir"), 0755)
	_ = os.MkdirAll(filepath.Join(tmp, "AlphaSecond"), 0755)
	_ = os.MkdirAll(filepath.Join(tmp, ".hidden_dir"), 0755)
	_ = os.WriteFile(filepath.Join(tmp, "alpha_file.txt"), []byte("hello"), 0644)
	_ = os.WriteFile(filepath.Join(tmp, "beta.log"), []byte("world"), 0644)

	// 1. Directory listing sorts normal dirs before hidden dirs and files.
	resp, ok := completeHostPath(tmp+string(filepath.Separator), "all", 20)
	if !ok {
		t.Fatalf("expected valid path completion")
	}
	if len(resp.Entries) != 5 {
		t.Fatalf("expected 5 entries, got %d (%+v)", len(resp.Entries), resp.Entries)
	}
	if !resp.Entries[0].IsDir || !resp.Entries[1].IsDir || !resp.Entries[2].IsDir {
		t.Fatalf("directories must be sorted before files: %+v", resp.Entries)
	}
	if resp.Entries[2].Name != ".hidden_dir" {
		t.Fatalf("hidden dir should sort after normal dirs when prefix is empty, got %+v", resp.Entries)
	}

	// 2. Prefix filter + mode=dir returns only matching directories (case-insensitive).
	prefixQ := filepath.Join(tmp, "alp")
	respDir, ok := completeHostPath(prefixQ, "dir", 20)
	if !ok {
		t.Fatalf("expected prefix dir completion ok")
	}
	if len(respDir.Entries) != 2 {
		t.Fatalf("expected 2 matching dirs for 'alp', got %+v", respDir.Entries)
	}
	for _, e := range respDir.Entries {
		if !e.IsDir {
			t.Fatalf("mode=dir must not include files: %+v", e)
		}
	}

	// 3. Prefix filter + mode=all returns dirs + files.
	respAll, ok := completeHostPath(prefixQ, "all", 20)
	if !ok || len(respAll.Entries) != 3 {
		t.Fatalf("expected 3 matching entries for 'alp' (2 dirs + 1 file), got ok=%v entries=%+v", ok, respAll.Entries)
	}

	// 4. Unsafe UNC path (including mixed slashes & file:/// UNC), device path, and control chars must be rejected.
	for _, bad := range []string{
		`\\evil-server\share\file`,
		`//evil-server/share/file`,
		`\/evil-server\share`,
		`/\evil-server/share`,
		`/\.\COM1`,
		`file:///\evil-server/share`,
		tmp + "\x00evil",
	} {
		if _, ok := completeHostPath(bad, "all", 10); ok {
			t.Fatalf("unsafe query %q must be rejected", bad)
		}
	}
}
