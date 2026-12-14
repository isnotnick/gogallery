package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestScanAndBrowse(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	files := []FoundFile{
		{Path: "top.jpg", Kind: KindImage, Size: 1, MTime: 1},
		{Path: "a/b/deep.mp4", Kind: KindVideo, Size: 2, MTime: 2},
		{Path: "a/one.png", Kind: KindImage, Size: 3, MTime: 3},
		{Path: "a/Two_100%.jpg", Kind: KindImage, Size: 4, MTime: 4},
	}
	added, updated, removed, err := s.ApplyScan(ctx, files)
	if err != nil || added != 4 || updated != 0 || removed != 0 {
		t.Fatalf("first scan: %d %d %d %v", added, updated, removed, err)
	}

	dirs, err := s.SubDirs(ctx, "")
	if err != nil || len(dirs) != 1 || dirs[0].Path != "a" || dirs[0].Count != 3 || dirs[0].Cover == 0 {
		t.Fatalf("root subdirs: %+v %v", dirs, err)
	}
	cover, _ := s.Get(ctx, dirs[0].Cover)
	if cover.Kind != KindImage {
		t.Errorf("folder cover should prefer an image, got %s", cover.Path)
	}
	if !s.DirExists(ctx, "a/b") || s.DirExists(ctx, "nope") {
		t.Error("DirExists wrong")
	}

	items, total, err := s.ListDir(ctx, "a", ListOptions{})
	if err != nil || total != 2 || items[0].Name != "one.png" || items[1].Name != "Two_100%.jpg" {
		t.Fatalf("list a: %+v %d %v", items, total, err)
	}
	items, _, _ = s.ListDir(ctx, "a", ListOptions{Sort: "newest"})
	if items[0].Name != "Two_100%.jpg" {
		t.Errorf("newest first: got %s", items[0].Name)
	}
	prev, next, pos, n, err := s.Neighbours(ctx, items[0], ListOptions{})
	if err != nil || prev == 0 || next != 0 || pos != 2 || n != 2 {
		t.Errorf("neighbours: %d %d %d %d %v", prev, next, pos, n, err)
	}

	// LIKE wildcards in the query must be literal.
	if _, total, _ := s.Search(ctx, "100%", ListOptions{}); total != 1 {
		t.Errorf("search 100%%: %d results", total)
	}
	if _, total, _ := s.Search(ctx, "o_e", ListOptions{}); total != 0 {
		t.Errorf("search o_e should not treat _ as a wildcard: %d results", total)
	}
	if _, total, _ := s.Search(ctx, "a deep", ListOptions{}); total != 1 {
		t.Errorf("multi-word search: %d results", total)
	}

	// Thumbnails and previews; changing a file clears them.
	img := items[0]
	if err := s.SetThumb(ctx, img.ID, []byte("jpeg")); err != nil {
		t.Fatal(err)
	}
	if b, err := s.Thumb(ctx, img.ID); err != nil || string(b) != "jpeg" {
		t.Fatalf("thumb: %q %v", b, err)
	}
	if pending := s.PendingCount(ctx); pending != 3 {
		t.Errorf("pending = %d, want 3", pending)
	}
	files[3].MTime = 99
	files = files[1:] // top.jpg deleted
	added, updated, removed, err = s.ApplyScan(ctx, files)
	if err != nil || added != 0 || updated != 1 || removed != 1 {
		t.Fatalf("second scan: %d %d %d %v", added, updated, removed, err)
	}
	if _, err := s.Thumb(ctx, img.ID); err != ErrNotFound {
		t.Errorf("thumbnail should be cleared when the file changes: %v", err)
	}
	if _, total, _ := s.ListDir(ctx, "", ListOptions{}); total != 0 {
		t.Errorf("deleted file still listed")
	}

	// Sessions.
	if err := s.CreateSession(ctx, "tok", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if exp, err := s.SessionExpiry(ctx, "tok"); err != nil || exp.Before(time.Now()) {
		t.Errorf("session: %v %v", exp, err)
	}
	s.DeleteSession(ctx, "tok")
	if _, err := s.SessionExpiry(ctx, "tok"); err != ErrNotFound {
		t.Errorf("deleted session: %v", err)
	}
}
