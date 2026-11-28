package store

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"dht-scanner/metadata"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newStore(t *testing.T) *Store {
	t.Helper()
	return open(t, filepath.Join(t.TempDir(), "test.db"))
}

func hash(b byte) [20]byte {
	var h [20]byte
	for i := range h {
		h[i] = b
	}
	return h
}

var ctx = context.Background()

// torrent describes a torrent that has these files and no others.
func torrent(name string, files []metadata.File) *metadata.Info {
	info := &metadata.Info{Name: name, Files: files, FileCount: len(files)}
	for _, f := range files {
		info.TotalSize += f.Size
	}
	return info
}

func ids(entries []Entry) []int64 {
	out := make([]int64, len(entries))
	for i, e := range entries {
		out[i] = e.ID
	}
	return out
}

func TestAddHasGet(t *testing.T) {
	s := newStore(t)
	found := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	files := []metadata.File{{Path: "docs/readme.txt", Size: 10}, {Path: "setup.exe", Size: 1 << 40}}

	if s.Has(hash(1)) {
		t.Fatal("Has is true in an empty store")
	}
	fresh, err := s.Add(hash(1), found, torrent("Example", files))
	if err != nil || !fresh {
		t.Fatalf("Add = %v, %v; want true, nil", fresh, err)
	}
	if !s.Has(hash(1)) {
		t.Error("Has is false after Add")
	}

	got, err := s.Get(ctx, hash(1))
	if err != nil || got == nil {
		t.Fatalf("Get = %v, %v", got, err)
	}
	want := &Entry{ID: got.ID, InfoHash: hash(1), FoundAt: found, Name: "Example", Files: files, FileCount: 2, TotalSize: 10 + 1<<40}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}

	if missing, err := s.Get(ctx, hash(2)); missing != nil || err != nil {
		t.Errorf("Get of an unknown hash = %v, %v; want nil, nil", missing, err)
	}
}

func TestAddKeepsTheFirstVersion(t *testing.T) {
	s := newStore(t)
	first := time.Unix(1000, 0).UTC()
	if _, err := s.Add(hash(1), first, torrent("first", nil)); err != nil {
		t.Fatal(err)
	}
	fresh, err := s.Add(hash(1), first.Add(time.Hour), torrent("second", nil))
	if err != nil || fresh {
		t.Fatalf("second Add = %v, %v; want false, nil", fresh, err)
	}
	got, _ := s.Get(ctx, hash(1))
	if got.Name != "first" || !got.FoundAt.Equal(first) {
		t.Errorf("stored entry changed: %+v", got)
	}
	if n, _ := s.Count(ctx); n != 1 {
		t.Errorf("Count = %d, want 1", n)
	}
}

func TestListings(t *testing.T) {
	s := newStore(t)
	for i := 1; i <= 5; i++ {
		if _, err := s.Add(hash(byte(i)), time.Unix(int64(i), 0), torrent(fmt.Sprint("t", i), nil)); err != nil {
			t.Fatal(err)
		}
	}
	latest, err := s.Latest(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(latest); !reflect.DeepEqual(got, []int64{5, 4, 3}) {
		t.Errorf("Latest(3) ids = %v, want [5 4 3]", got)
	}
	before, _ := s.Before(ctx, 3, 10)
	if got := ids(before); !reflect.DeepEqual(got, []int64{2, 1}) {
		t.Errorf("Before(3) ids = %v, want [2 1]", got)
	}
	after, _ := s.After(ctx, 3, 10)
	if got := ids(after); !reflect.DeepEqual(got, []int64{4, 5}) {
		t.Errorf("After(3) ids = %v, want [4 5]", got)
	}
	if none, _ := s.After(ctx, 5, 10); len(none) != 0 {
		t.Errorf("After(5) returned %d entries, want none", len(none))
	}
	// A limit out of range is clamped rather than refused.
	if all, _ := s.Latest(ctx, 0); len(all) != 1 {
		t.Errorf("Latest(0) returned %d entries, want 1", len(all))
	}
	if all, _ := s.Latest(ctx, 1<<30); len(all) != 5 {
		t.Errorf("Latest(huge) returned %d entries, want 5", len(all))
	}
}

func TestPurge(t *testing.T) {
	s := newStore(t)
	now := time.Unix(1_000_000, 0)
	s.Add(hash(1), now.Add(-8*24*time.Hour), torrent("old", nil))
	s.Add(hash(2), now.Add(-6*24*time.Hour), torrent("recent", nil))

	n, err := s.Purge(now.Add(-7 * 24 * time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("Purge = %d, %v; want 1, nil", n, err)
	}
	if s.Has(hash(1)) {
		t.Error("the old torrent survived the purge")
	}
	if !s.Has(hash(2)) {
		t.Error("the recent torrent was purged")
	}
	// A purged torrent counts as new when it is found again, and its id is
	// not reused, so a reader following the list by id still sees it.
	fresh, err := s.Add(hash(1), now, torrent("old", nil))
	if err != nil || !fresh {
		t.Fatalf("Add after purge = %v, %v; want true, nil", fresh, err)
	}
	if again, _ := s.Get(ctx, hash(1)); again.ID != 3 {
		t.Errorf("id after re-adding = %d, want 3", again.ID)
	}
}

func TestReopenKeepsTorrents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(hash(7), time.Unix(42, 0), torrent("kept", []metadata.File{{Path: "a", Size: 1}})); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s = open(t, path)
	if !s.Has(hash(7)) {
		t.Fatal("Has is false after reopening the database")
	}
	got, _ := s.Get(ctx, hash(7))
	if got.Name != "kept" || len(got.Files) != 1 {
		t.Errorf("entry after reopening: %+v", got)
	}
}

func TestRoundTripOfAwkwardTorrents(t *testing.T) {
	s := newStore(t)

	// A non-Latin name, written with escapes to keep the source ASCII.
	const name = "\u0444\u0438\u043B\u044C\u043C.mkv"
	many := make([]metadata.File, 5000)
	for i := range many {
		many[i] = metadata.File{Path: fmt.Sprintf("dir %d/%s", i%50, name), Size: int64(i) << 20}
	}
	cases := map[byte][]metadata.File{
		1: many,
		2: {{Path: name, Size: 0}},
		3: {{Path: "a <b> & \"c\"\n", Size: 1<<62 + 1}},
		4: nil,
	}
	for b, files := range cases {
		if _, err := s.Add(hash(b), time.Unix(1, 0), torrent(name, files)); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(ctx, hash(b))
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != name {
			t.Errorf("case %d: name = %q, want %q", b, got.Name, name)
		}
		if len(got.Files) != len(files) {
			t.Fatalf("case %d: %d files, want %d", b, len(got.Files), len(files))
		}
		for i := range files {
			if got.Files[i] != files[i] {
				t.Fatalf("case %d: file %d = %+v, want %+v", b, i, got.Files[i], files[i])
			}
		}
	}
}

// The count and the size of a torrent are its own, not those of the files
// that were kept for it.
func TestCountAndSizeCoverTheFilesLeftOut(t *testing.T) {
	s := newStore(t)
	info := &metadata.Info{
		Name:      "huge",
		Files:     []metadata.File{{Path: "a", Size: 1}, {Path: "b", Size: 2}},
		FileCount: 100_000,
		TotalSize: 1 << 50,
	}
	if _, err := s.Add(hash(1), time.Unix(1, 0), info); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, hash(1))
	if err != nil {
		t.Fatal(err)
	}
	if got.FileCount != 100_000 || got.TotalSize != 1<<50 || len(got.Files) != 2 {
		t.Errorf("got %d files of %d bytes with %d kept; want 100000, 2^50 and 2", got.FileCount, got.TotalSize, len(got.Files))
	}
}

// A row written before the count and the size were stored holds every file,
// and the two are worked out from them.
func TestRowsWithoutACountAreCountedFromTheirFiles(t *testing.T) {
	s := newStore(t)
	old, err := proto.Marshal(&Torrent{Name: "old", Files: []*TorrentFile{{Path: "a", Size: 3}, {Path: "b", Size: 4}}})
	if err != nil {
		t.Fatal(err)
	}
	h := hash(1)
	if _, err := s.insert.Exec(h[:], int64(1), old); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.FileCount != 2 || got.TotalSize != 7 {
		t.Errorf("got %d files of %d bytes, want 2 of 7", got.FileCount, got.TotalSize)
	}
}

func TestConcurrentWritersAndReaders(t *testing.T) {
	s := newStore(t)
	const writers, each = 8, 50
	done := make(chan error, writers*2)
	for w := range writers {
		go func() {
			for i := range each {
				var h [20]byte
				h[0], h[1] = byte(w), byte(i)
				if _, err := s.Add(h, time.Unix(1, 0), torrent("x", nil)); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
		go func() {
			for range each {
				if _, err := s.Latest(ctx, 10); err != nil {
					done <- err
					return
				}
				s.Has(hash(byte(w)))
			}
			done <- nil
		}()
	}
	for range writers * 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := s.Count(ctx); n != writers*each {
		t.Errorf("Count = %d, want %d", n, writers*each)
	}
}

func TestSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}

	if v, ok, err := s.Setting(ctx, "crawling.enabled"); v != "" || ok || err != nil {
		t.Errorf("unset setting = %q, %v, %v; want absent", v, ok, err)
	}
	for _, want := range []string{"false", "true", "false"} {
		if err := s.SetSetting("crawling.enabled", want); err != nil {
			t.Fatal(err)
		}
		if v, ok, err := s.Setting(ctx, "crawling.enabled"); v != want || !ok || err != nil {
			t.Errorf("setting = %q, %v, %v; want %q", v, ok, err, want)
		}
	}
	// Keys are independent of each other.
	if err := s.SetSetting("other", "x"); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.Setting(ctx, "crawling.enabled"); v != "false" {
		t.Errorf("setting changed to %q when another key was written", v)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// A setting outlives the process, which is the point of keeping it here.
	s = open(t, path)
	if v, ok, _ := s.Setting(ctx, "crawling.enabled"); v != "false" || !ok {
		t.Errorf("after reopening: %q, %v; want false, present", v, ok)
	}
}
