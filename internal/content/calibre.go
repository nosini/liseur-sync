//go:build unix

package content

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sync"
	"syscall"
	"time"

	"github.com/chmouel/liseur-sync/internal/calibre"
	"github.com/chmouel/liseur-sync/internal/store"
	"github.com/chmouel/liseur-sync/internal/workident"
)

// IsCalibreFolder reports whether a directory is a Calibre library,
// which is the only thing that decides a folder's kind. There is no
// setting for it: a metadata.db at the root means the curator has a
// catalog and this server should read it rather than second-guess it.
func IsCalibreFolder(rootPath string) bool {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return false
	}
	defer root.Close()
	info, err := root.Lstat(calibre.MetadataDB)
	return err == nil && info.Mode().IsRegular()
}

// reconcileCalibre reads a Calibre library's own catalog.
//
// Two things make this different from a plain pass, and both are
// deliberate:
//
//   - Books are keyed by Calibre's book id, never by path. Calibre
//     rewrites a book's directory name whenever its title or author
//     changes, so a path-keyed pass would read every metadata edit as
//     one book vanishing and another appearing — losing the reader's
//     position each time.
//   - Metadata is re-read on every pass, whatever the EPUB's stat says.
//     The interesting changes — series, tags, description, the chosen
//     cover.jpg — happen in metadata.db and never touch the publication
//     file, so a stat gate would make this server permanently blind to
//     them. Reading a few thousand rows out of a local SQLite file is
//     cheap.
//
// The file's bytes are another matter. Hashing every book and every
// cover.jpg on every pass reads the whole library each time — every
// half hour, and again after every write Calibre makes to metadata.db
// — and on a library of a few gigabytes that is hundreds of gigabytes
// of reads a day for digests that did not change. So the digests, and
// only the digests, sit behind the same stat gate a plain folder uses:
// a file whose path, size and modification time all match what was
// recorded keeps its recorded digest without being opened.
//
// Nothing is written: metadata.db is opened read-only, and no seam is
// left here for a future write side.
func (r *Reconciler) reconcileCalibre(
	ctx context.Context, folder store.Folder,
) (store.ReconcileResult, error) {
	library, err := calibre.Open(folder.RootPath)
	if err != nil {
		// A library that cannot be opened says nothing about the books
		// it holds, so this is an error rather than an empty pass.
		return store.ReconcileResult{}, err
	}
	defer library.Close()

	books, err := library.Books(ctx)
	if err != nil {
		return store.ReconcileResult{}, err
	}

	root, err := os.OpenRoot(folder.RootPath)
	if err != nil {
		return store.ReconcileResult{}, err
	}
	defer root.Close()

	// What the catalog already holds, so a book that has been unservable
	// for weeks does not say so again on every half-hourly pass: the
	// interesting moments are becoming missing and coming back, and the
	// prior status is what tells them apart from staying gone.
	known, err := r.catalog.BooksInFolder(ctx, folder.ID)
	if err != nil {
		return store.ReconcileResult{}, err
	}
	pass := &calibrePass{
		root:   root,
		prior:  make(map[int64]store.KnownBook, len(known)),
		covers: r.covers.forFolder(folder.ID),
		seen:   map[string]coverStat{},
	}
	for _, b := range known {
		if b.CalibreID != nil {
			pass.prior[*b.CalibreID] = b
		}
	}

	observed := make([]store.ObservedBook, 0, len(books))
	complete := true
	// Transitions are worth an INFO line, but only once the store has
	// committed them: a line written during the scan would claim a
	// change a failed reconcile never made, then claim it again on the
	// retry that did.
	type transition struct {
		msg       string
		calibreID int64
		title     string
	}
	var transitions []transition
	for _, book := range books {
		if err := ctx.Err(); err != nil {
			return store.ReconcileResult{}, err
		}
		formats := book.ReadableFormats()
		if len(formats) == 0 {
			// A book Calibre holds in some other format is a book this
			// server cannot serve. Skipping it is not incompleteness:
			// the pass saw it and knows exactly what it is. It is still
			// reported, because metadata.db listing it is what tells the
			// store this is an unservable book rather than a deleted one
			// — a distinction that decides whether the row and everyone's
			// reading of it are kept (ADR-0022).
			calibreID := book.ID
			observed = append(observed, store.ObservedBook{
				CalibreID:  &calibreID,
				Unservable: true,
			})
			continue
		}
		obs, err := r.readCalibreBookFormats(ctx, pass, book, formats)
		if err != nil {
			// A file that is simply not there is a complete observation,
			// not a failure to look: metadata.db lists the book, the
			// disk does not hold it, and both facts are known. It is
			// reported as unservable so the row and everyone's reading
			// of it survive, and so one such book does not declare the
			// whole pass blind and stop it concluding anything.
			if errors.Is(err, fs.ErrNotExist) {
				// Say it once, when it happens: only a book the catalog
				// held as active has just vanished. One it already
				// carries as missing has been reported, and one it never
				// held stays a debug line too — the store keeps no row
				// for a book that has never been servable, so an INFO
				// here would repeat every pass, forever. A half-hourly
				// reminder is noise an operator learns to ignore, which
				// is worse than silence.
				switch pass.prior[book.ID].Status {
				case store.BookActive:
					transitions = append(transitions, transition{
						"calibre book has no file on disk",
						book.ID, book.Title})
				case store.BookMissing:
					r.log.Debug("calibre book still has no file on disk",
						"folder", folder.ID, "calibre_id", book.ID,
						"title", book.Title)
				default:
					r.log.Debug("calibre book has never had a file on disk",
						"folder", folder.ID, "calibre_id", book.ID,
						"title", book.Title)
				}
				calibreID := book.ID
				observed = append(observed, store.ObservedBook{
					CalibreID:  &calibreID,
					Unservable: true,
				})
				continue
			}
			r.log.Warn("skipping unreadable calibre book",
				"folder", folder.ID, "calibre_id", book.ID, "error", err)
			complete = false
			continue
		}
		// The other half of the transition: the file is back, so the
		// store will return the row to active, and the log says which
		// book that was rather than leaving a bare returned=1 counter.
		if pass.prior[book.ID].Status == store.BookMissing {
			transitions = append(transitions, transition{
				"calibre book has a file on disk again",
				book.ID, book.Title})
		}
		observed = append(observed, obs)
	}
	now := r.now()
	result, err := r.catalog.ReconcileFolder(ctx, folder.ID, observed, complete, now)
	if err != nil {
		return store.ReconcileResult{}, err
	}
	r.covers.replace(folder.ID, pass.seen)
	for _, tr := range transitions {
		r.log.Info(tr.msg, "folder", folder.ID,
			"calibre_id", tr.calibreID, "title", tr.title)
	}
	abRes, err := r.reconcileCalibreAudiobooks(ctx, folder, root, books, now)
	if err != nil {
		return result, err
	}
	result.Added += abRes.Added
	result.Updated += abRes.Updated
	result.Replaced += abRes.Replaced
	result.Returned += abRes.Returned
	result.Missing += abRes.Missing
	result.Purged += abRes.Purged
	return result, nil
}

// calibrePass is what one pass over a Calibre library carries from
// book to book: the open root, what the catalog recorded for each
// Calibre id, and the cover stats the previous pass left behind
// alongside the ones this pass is collecting.
type calibrePass struct {
	root   *os.Root
	prior  map[int64]store.KnownBook
	covers map[string]coverStat
	seen   map[string]coverStat
}

// readCalibreBookFormats reads the first of a book's formats that is
// actually on the disk.
//
// Calibre's format rows outlive the files they name: deleting a book's
// EPUB after converting it to KEPUB leaves the EPUB row behind, and a
// reader that insisted on the first row would call a book unreadable
// while its file sat in the same directory. A missing file is therefore
// a reason to try the next format, not a reason to give up.
//
// The error returned when every format fails is the first one, which is
// the one about the format the library prefers.
func (r *Reconciler) readCalibreBookFormats(
	ctx context.Context, pass *calibrePass, book calibre.Book, formats []calibre.Format,
) (store.ObservedBook, error) {
	var first error
	for _, format := range formats {
		obs, err := r.readCalibreBook(ctx, pass, book, format)
		if err == nil {
			return obs, nil
		}
		if first == nil {
			first = err
		}
		// Anything other than an absent file is a real failure to read a
		// file that is there — a permission, a device error, a symlink
		// refused — and the pass must not paper over it by silently
		// serving a different edition of the book.
		if !errors.Is(err, fs.ErrNotExist) {
			return store.ObservedBook{}, err
		}
	}
	return store.ObservedBook{}, first
}

// readCalibreBook builds one observation from Calibre's row plus the
// stat and digests of the file it names.
func (r *Reconciler) readCalibreBook(
	ctx context.Context, pass *calibrePass, book calibre.Book, format calibre.Format,
) (store.ObservedBook, error) {
	relative := book.RelativePath(format)
	if !SafeRelativePath(relative) {
		return store.ObservedBook{}, ErrUnsafePath
	}
	file, err := calibreBookFile(pass, book.ID, relative)
	if err != nil {
		return store.ObservedBook{}, err
	}

	calibreID := book.ID
	obs := store.ObservedBook{
		CalibreID:        &calibreID,
		RelativePath:     relative,
		SizeBytes:        file.size,
		MTime:            file.mtime,
		ContentSHA256:    file.sha256,
		PartialMD5:       file.partialMD5,
		OriginalFilename: path.Base(relative),
		MediaType:        "application/epub+zip",
		Title:            book.Title,
		Description:      book.Description,
		Publisher:        book.Publisher,
		Languages:        book.Languages,
		Tags:             calibre.SortedTags(book),
	}
	if book.Published != nil {
		obs.PublishedDate = book.Published.UTC().Format("2006-01-02")
	}
	if book.Series != "" {
		position := book.SeriesIndex
		obs.Series = append(obs.Series,
			store.ObservedSeries{Name: book.Series, Position: &position})
	}
	for i, author := range book.Authors {
		obs.Contributors = append(obs.Contributors, store.ObservedContributor{
			Name:     author,
			Role:     store.ContributorRoleAuthor,
			Position: i,
		})
	}
	for scheme, value := range book.Identifiers {
		obs.Identifiers = append(obs.Identifiers,
			store.BookIdentifier{Scheme: scheme, Value: value})
	}
	if cover, digest, ok := coverStamp(ctx, pass, book); ok {
		obs.CoverRelativePath = &cover
		obs.CoverSHA256 = digest
	}
	return obs, nil
}

// bookFile is the stat and digests of one publication file.
type bookFile struct {
	size       int64
	mtime      time.Time
	sha256     string
	partialMD5 string
}

// calibreBookFile stats and digests a Calibre book's file.
//
// A file the catalog already holds for this Calibre id, at this path,
// with the same size and modification time, keeps the digests recorded
// for it and is never opened. That is the stat gate a plain folder
// uses, with the same blind spot — bytes rewritten in place within the
// same second at the same size — and it leaves everything else about
// the book to metadata.db, which is still read in full on every pass.
// A row that has no fingerprint yet does not qualify, so the one read
// that fills it in still happens.
func calibreBookFile(pass *calibrePass, calibreID int64, relative string) (bookFile, error) {
	if prior, ok := pass.prior[calibreID]; ok && prior.RelativePath == relative &&
		prior.ContentSHA256 != "" && prior.PartialMD5 != "" {
		// Lstat, not Stat: a symlink fails the regular-file test and
		// falls through to the open below, which refuses it exactly as
		// it always has.
		info, err := pass.root.Lstat(relative)
		if err == nil && info.Mode().IsRegular() &&
			sameStat(prior, info.Size(), info.ModTime()) {
			return bookFile{
				size:       info.Size(),
				mtime:      info.ModTime().UTC(),
				sha256:     prior.ContentSHA256,
				partialMD5: prior.PartialMD5,
			}, nil
		}
	}

	opened, err := pass.root.OpenFile(relative, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return bookFile{}, err
	}
	defer opened.Close()
	info, err := opened.Stat()
	if err != nil {
		return bookFile{}, err
	}
	if !info.Mode().IsRegular() {
		return bookFile{}, ErrUnsafePath
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, opened); err != nil {
		return bookFile{}, err
	}
	// Read positionally, so it does not disturb the offset the copy
	// above left behind.
	fingerprint, err := workident.PartialMD5(opened, info.Size())
	if err != nil {
		return bookFile{}, err
	}
	return bookFile{
		size:       info.Size(),
		mtime:      info.ModTime().UTC(),
		sha256:     hex.EncodeToString(digest.Sum(nil)),
		partialMD5: fingerprint,
	}, nil
}

// coverStamp records the curator's chosen cover.jpg by digest, so a
// replaced cover invalidates the cache instead of being served stale
// under a key naming the old image. A missing cover is not a failure:
// the publication's own is rendered on demand.
//
// A cover whose size and modification time match what the previous
// pass saw keeps that pass's digest without being read again.
func coverStamp(
	ctx context.Context, pass *calibrePass, book calibre.Book,
) (string, string, bool) {
	if !book.HasCover {
		return "", "", false
	}
	if err := ctx.Err(); err != nil {
		return "", "", false
	}
	relative := book.CoverPath()
	if !SafeRelativePath(relative) {
		return "", "", false
	}
	if info, err := pass.root.Lstat(relative); err == nil && info.Mode().IsRegular() {
		if before, ok := pass.covers[relative]; ok &&
			before.size == info.Size() && before.mtime.Equal(info.ModTime()) {
			pass.seen[relative] = before
			return relative, before.digest, true
		}
	}
	opened, err := pass.root.OpenFile(relative, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", "", false
	}
	defer opened.Close()
	info, err := opened.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxCoverBytes {
		return "", "", false
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, io.LimitReader(opened, MaxCoverBytes)); err != nil {
		return "", "", false
	}
	sum := hex.EncodeToString(digest.Sum(nil))
	pass.seen[relative] = coverStat{size: info.Size(), mtime: info.ModTime(), digest: sum}
	return relative, sum, true
}

// coverStat is what a pass remembers of a cover.jpg it hashed.
type coverStat struct {
	size   int64
	mtime  time.Time
	digest string
}

// coverMemo holds, per folder, the covers the last pass hashed, so the
// next one can tell which need hashing again.
//
// It lives in memory only. The catalog records a cover's digest but not
// its stat, and reading every cover once more after a restart costs
// less than a schema change would. It saves reads and decides nothing:
// a pass with an empty memo reaches the same digests by hashing. Each
// pass replaces its folder's map whole rather than editing it, so a
// cover the library no longer lists does not linger, and a map handed
// to a pass is never written to while it reads it.
type coverMemo struct {
	mu       sync.Mutex
	byFolder map[string]map[string]coverStat
}

func (m *coverMemo) forFolder(folderID string) map[string]coverStat {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.byFolder[folderID]
}

func (m *coverMemo) replace(folderID string, covers map[string]coverStat) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byFolder == nil {
		m.byFolder = map[string]map[string]coverStat{}
	}
	m.byFolder[folderID] = covers
}
