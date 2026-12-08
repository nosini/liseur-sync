//go:build linux

package content

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chmouel/liseur-sync/internal/calibre"
	"github.com/chmouel/liseur-sync/internal/store"
)

// The tests in this file prove a file was not read the only way a
// test can see it: its bytes are replaced behind the pass's back with
// others of the same length, and its modification time is put back. A
// pass that read the file would report the new digest; one that trusted
// its stat reports the old one.

const (
	gateBookPath  = "A Writer/Here (1)/Here.epub"
	gateCoverPath = "A Writer/Here (1)/cover.jpg"
)

// writeGatedLibrary is writeCalibreLibrary with a cover for the book
// that is on the disk.
func writeGatedLibrary(t *testing.T) string {
	t.Helper()
	root := writeCalibreLibrary(t)
	execCalibre(t, root, `UPDATE books SET has_cover = 1 WHERE id = 1`)
	if err := os.WriteFile(filepath.Join(root, gateCoverPath),
		[]byte("a cover, in the old colours"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func execCalibre(t *testing.T, root, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(root, calibre.MetadataDB))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), statement); err != nil {
		t.Fatalf("exec: %v\n%s", err, statement)
	}
}

// swapBytesKeepingStat rewrites a file with different bytes of the
// same length and restores its modification time, and returns the
// digest of what it wrote.
func swapBytesKeepingStat(t *testing.T, root, relative string) string {
	t.Helper()
	full := filepath.Join(root, relative)
	info, err := os.Stat(full)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	for i := range body {
		body[i] ^= 0xff
	}
	if err := os.WriteFile(full, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(full, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	return digestOf(body)
}

func touchLater(t *testing.T, root, relative string) {
	t.Helper()
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(root, relative), later, later); err != nil {
		t.Fatal(err)
	}
}

func observedCalibreBook(t *testing.T, catalog *fakeCatalog, calibreID int64) store.ObservedBook {
	t.Helper()
	_, observed, _ := catalog.snapshot()
	for _, obs := range observed {
		if obs.CalibreID != nil && *obs.CalibreID == calibreID {
			return obs
		}
	}
	t.Fatalf("calibre book %d was not observed: %+v", calibreID, observed)
	return store.ObservedBook{}
}

// TestACalibrePassDoesNotReadAnUnchangedFile. Hashing every book and
// cover on every pass read a 5.4 GB library in full every half hour and
// after every write Calibre made to metadata.db. A file whose path,
// size and modification time match the catalog keeps its digest; one
// whose stat moved is read again.
func TestACalibrePassDoesNotReadAnUnchangedFile(t *testing.T) {
	root := writeGatedLibrary(t)
	catalog := newFakeCatalog()
	folder := store.Folder{ID: "f-calibre", RootPath: root, Kind: store.FolderCalibre}
	r := testReconciler(catalog)
	ctx := context.Background()

	if _, err := r.Reconcile(ctx, folder); err != nil {
		t.Fatal(err)
	}
	first := observedCalibreBook(t, catalog, 1)
	if first.ContentSHA256 == "" || first.PartialMD5 == "" || first.CoverSHA256 == "" {
		t.Fatalf("the first pass did not read the book and its cover: %+v", first)
	}

	newBook := swapBytesKeepingStat(t, root, gateBookPath)
	newCover := swapBytesKeepingStat(t, root, gateCoverPath)
	// A metadata edit with the file untouched is the common case, and
	// the gate must not hide it.
	execCalibre(t, root, `UPDATE books SET title = 'Here, retitled' WHERE id = 1`)

	if _, err := r.Reconcile(ctx, folder); err != nil {
		t.Fatal(err)
	}
	second := observedCalibreBook(t, catalog, 1)
	if second.ContentSHA256 != first.ContentSHA256 || second.PartialMD5 != first.PartialMD5 {
		t.Errorf("a book whose stat did not change was read again: %s, want %s",
			second.ContentSHA256, first.ContentSHA256)
	}
	if second.CoverSHA256 != first.CoverSHA256 {
		t.Errorf("a cover whose stat did not change was read again: %s, want %s",
			second.CoverSHA256, first.CoverSHA256)
	}
	if second.Title != "Here, retitled" {
		t.Errorf("metadata.db was not re-read behind the gate: title %q", second.Title)
	}
	if second.Unchanged {
		t.Error("a Calibre observation was marked Unchanged, which would make the store skip its metadata")
	}

	touchLater(t, root, gateBookPath)
	touchLater(t, root, gateCoverPath)
	if _, err := r.Reconcile(ctx, folder); err != nil {
		t.Fatal(err)
	}
	third := observedCalibreBook(t, catalog, 1)
	if third.ContentSHA256 != newBook {
		t.Errorf("a book whose modification time moved was not read again: %s, want %s",
			third.ContentSHA256, newBook)
	}
	if third.CoverSHA256 != newCover {
		t.Errorf("a cover whose modification time moved was not read again: %s, want %s",
			third.CoverSHA256, newCover)
	}
}

// TestACalibreBookWithoutAFingerprintIsReadOnce. A row catalogued
// before the KOReader fingerprint existed has nothing for the gate to
// carry forward, so the pass reads the file once to fill it in.
func TestACalibreBookWithoutAFingerprintIsReadOnce(t *testing.T) {
	root := writeGatedLibrary(t)
	catalog := newFakeCatalog()
	folder := store.Folder{ID: "f-calibre", RootPath: root, Kind: store.FolderCalibre}
	r := testReconciler(catalog)

	if _, err := r.Reconcile(context.Background(), folder); err != nil {
		t.Fatal(err)
	}
	catalog.mu.Lock()
	for i := range catalog.known[folder.ID] {
		catalog.known[folder.ID][i].PartialMD5 = ""
	}
	catalog.mu.Unlock()
	newBook := swapBytesKeepingStat(t, root, gateBookPath)

	if _, err := r.Reconcile(context.Background(), folder); err != nil {
		t.Fatal(err)
	}
	obs := observedCalibreBook(t, catalog, 1)
	if obs.PartialMD5 == "" || obs.ContentSHA256 != newBook {
		t.Errorf("a book with no fingerprint was not read: %+v", obs)
	}
}

// TestCoverDigestsAreRememberedInMemoryOnly. The catalog keeps a book's
// stat but not its cover's, so a reconciler that has not seen a cover
// yet — the first pass after a restart — hashes it, while the book file
// itself is still gated by what the catalog recorded.
func TestCoverDigestsAreRememberedInMemoryOnly(t *testing.T) {
	root := writeGatedLibrary(t)
	catalog := newFakeCatalog()
	folder := store.Folder{ID: "f-calibre", RootPath: root, Kind: store.FolderCalibre}

	if _, err := testReconciler(catalog).Reconcile(context.Background(), folder); err != nil {
		t.Fatal(err)
	}
	first := observedCalibreBook(t, catalog, 1)
	swapBytesKeepingStat(t, root, gateBookPath)
	newCover := swapBytesKeepingStat(t, root, gateCoverPath)

	restarted := testReconciler(catalog)
	if _, err := restarted.Reconcile(context.Background(), folder); err != nil {
		t.Fatal(err)
	}
	obs := observedCalibreBook(t, catalog, 1)
	if obs.ContentSHA256 != first.ContentSHA256 {
		t.Errorf("the book was read again after a restart although the catalog recorded its stat")
	}
	if obs.CoverSHA256 != newCover {
		t.Errorf("a restarted reconciler reused a cover digest it never computed: %s, want %s",
			obs.CoverSHA256, newCover)
	}
}
