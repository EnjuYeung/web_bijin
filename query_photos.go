package main

import (
	"sort"
	"strings"
)

const visiblePhotos = "broken = 0 AND width > 0 AND height > 0"
const thumbSHAColumn = "COALESCE((SELECT v.sha256 FROM variants v WHERE v.photo_id=photos.id AND v.source_version=photos.source_version AND v.profile='thumb-720'),'')"
const photoColumns = "id, rel_path, display_path, size, mtime_unix, width, height, broken, source_version," + thumbSHAColumn

func (s *store) migratePhotoQueries() error {
	has, err := s.hasColumn("photos", "album_path")
	if err != nil {
		return err
	}
	if !has {
		if _, err := s.db.Exec(`ALTER TABLE photos ADD COLUMN album_path TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// Also repairs records written by an older binary after a rollback.
	rows, err := s.db.Query(`SELECT id, display_path FROM photos WHERE album_path = ''`)
	if err != nil {
		return err
	}
	type backfill struct {
		id    int64
		album string
	}
	var missing []backfill
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			rows.Close()
			return err
		}
		missing = append(missing, backfill{id, photoAlbumID(path)})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stmt, err := tx.Prepare(`UPDATE photos SET album_path = ? WHERE id = ?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, row := range missing {
			if _, err := stmt.Exec(row.album, row.id); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	_, err = s.db.Exec(`
CREATE INDEX IF NOT EXISTS photos_visible_id ON photos(id)
WHERE broken = 0 AND width > 0 AND height > 0;
CREATE INDEX IF NOT EXISTS photos_visible_album_time ON photos(album_path, mtime_unix DESC, id DESC)
WHERE broken = 0 AND width > 0 AND height > 0;
`)
	return err
}

type photoIndex struct {
	snapshot uint64
	shared   bool // only the photos with an active share
	ids      []int64
	albums   map[string][]int64
}

func (s *store) photoIndex() (*photoIndex, error) {
	return s.cache.index.get(&s.cache.indexRevision, func(uint64) (*photoIndex, error) {
		return s.readPhotoIndex(visiblePhotos, s.cache.index.builds.Load(), false)
	})
}

// sharedPhotoIndex follows every share change. The full index above does not,
// so opening or stopping a share never reshuffles the whole gallery.
func (s *store) sharedPhotoIndex() (*photoIndex, error) {
	return s.cache.sharedIndex.get(&s.cache.shareRevision, func(snapshot uint64) (*photoIndex, error) {
		return s.readPhotoIndex(visiblePhotos+" AND "+sharedPhotos, snapshot, true)
	})
}

// readPhotoIndex reads the IDs of the photos matching where, grouped by album.
func (s *store) readPhotoIndex(where string, snapshot uint64, shared bool) (*photoIndex, error) {
	rows, err := s.db.Query("SELECT id, album_path FROM photos WHERE " + where)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	index := &photoIndex{snapshot: snapshot, shared: shared, albums: make(map[string][]int64)}
	for rows.Next() {
		var id int64
		var album string
		if err := rows.Scan(&id, &album); err != nil {
			return nil, err
		}
		index.ids = append(index.ids, id)
		index.albums[album] = append(index.albums[album], id)
	}
	return index, rows.Err()
}

type rankedPhoto struct {
	rank uint64
	id   int64
}
type photoOrderKey struct {
	snapshot uint64
	seed     int64
	album    string
	shared   bool
}

func (s *store) photoOrder(index *photoIndex, seed int64, album string) ([]rankedPhoto, error) {
	key := photoOrderKey{index.snapshot, seed, album, index.shared}
	return s.cache.orders.get(key, photoOrderLimits, func() ([]rankedPhoto, error) {
		ids := index.ids
		if album != "" {
			ids = index.albums[album]
		}
		order := make([]rankedPhoto, len(ids))
		for i, id := range ids {
			order[i] = rankedPhoto{photoRank(seed, id), id}
		}
		sort.Slice(order, func(i, j int) bool {
			return order[i].rank < order[j].rank || (order[i].rank == order[j].rank && order[i].id < order[j].id)
		})
		return order, nil
	}, func(order []rankedPhoto) int64 { return int64(len(order))*16 + int64(len(album)) + 128 })
}

func (s *store) photosByIDs(order []rankedPhoto, album string, shared bool) (map[int64]photo, error) {
	out := make(map[int64]photo, len(order))
	if len(order) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(order)+1)
	for _, p := range order {
		args = append(args, p.id)
	}
	query := "SELECT " + photoColumns + " FROM photos WHERE " + visiblePhotos +
		" AND id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(order)), ",") + ")"
	if album != "" {
		query += " AND album_path = ?"
		args = append(args, album)
	}
	if shared {
		query += " AND " + sharedPhotos
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p photo
		var broken int
		if err := rows.Scan(&p.ID, &p.SourceKey, &p.RelPath, &p.Size, &p.MtimeUnix, &p.Width, &p.Height, &broken, &p.SourceVersion, &p.ThumbSHA); err != nil {
			return nil, err
		}
		p.Broken = broken != 0
		out[p.ID] = p
	}
	return out, rows.Err()
}

// photoPage is one page of the gallery, of one album when album is set and of
// the shared photos only when shared is set.
func (s *store) photoPage(seed int64, album string, afterRank uint64, afterID int64, limit int, shared bool) ([]photo, int, *string, error) {
	load := s.photoIndex
	if shared {
		load = s.sharedPhotoIndex
	}
	index, err := load()
	if err != nil {
		return nil, 0, nil, err
	}
	order, err := s.photoOrder(index, seed, album)
	if err != nil {
		return nil, 0, nil, err
	}
	start := 0
	if afterID > 0 {
		start = sort.Search(len(order), func(i int) bool {
			return order[i].rank > afterRank || (order[i].rank == afterRank && order[i].id > afterID)
		})
	}
	limit = pickLimit(limit)
	photos := make([]photo, 0, limit)
	consumed := start
	for consumed < len(order) && len(photos) < limit {
		end := min(consumed+limit-len(photos), len(order))
		batch := order[consumed:end]
		found, err := s.photosByIDs(batch, album, shared)
		if err != nil {
			return nil, 0, nil, err
		}
		for _, entry := range batch {
			if p, ok := found[entry.id]; ok {
				photos = append(photos, p)
			}
		}
		consumed = end
	}
	var next *string
	if consumed > start && consumed < len(order) {
		cursor := formatCursor(seed, photo{ID: order[consumed-1].id})
		next = &cursor
	}
	return photos, len(order), next, nil
}

// leadWith puts photo id first on a first page when it belongs to the same
// view (album, shared only); otherwise the page is unchanged and the browser
// knows the photo is gone. The photo keeps its place in the random order
// too: a later page repeats it and the browser drops the repeat.
func (s *store) leadWith(page []photo, id int64, album string, shared bool) ([]photo, error) {
	found, err := s.photosByIDs([]rankedPhoto{{id: id}}, album, shared)
	if err != nil {
		return nil, err
	}
	lead, ok := found[id]
	if !ok {
		return page, nil
	}
	out := make([]photo, 0, len(page)+1)
	out = append(out, lead)
	for _, p := range page {
		if p.ID != id {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *store) albumSummaries() ([]albumSummary, error) {
	return s.cache.albums.get(&s.cache.albumRevision, func(uint64) ([]albumSummary, error) {
		// The correlated cover lookup uses the album/time index. This statement
		// reads one consistent snapshot and returns one complete cover per album.
		rows, err := s.db.Query(`
WITH summary AS (
 SELECT album_path, COUNT(*) AS photo_count, MIN(mtime_unix) AS added
 FROM photos WHERE ` + visiblePhotos + ` GROUP BY album_path
)
SELECT a.album_path, a.photo_count, a.added,
 p.id, p.rel_path, p.display_path, p.size, p.mtime_unix, p.width, p.height, p.broken, p.source_version,
 COALESCE((SELECT v.sha256 FROM variants v WHERE v.photo_id=p.id AND v.source_version=p.source_version AND v.profile='thumb-720'),'')
FROM summary a JOIN photos p ON p.id = (
 SELECT id FROM photos WHERE album_path = a.album_path AND ` + visiblePhotos + `
 ORDER BY mtime_unix DESC, id DESC LIMIT 1
)`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var albums []albumSummary
		for rows.Next() {
			var a albumSummary
			var broken int
			p := &a.Cover
			if err := rows.Scan(&a.ID, &a.Count, &a.Added, &p.ID, &p.SourceKey, &p.RelPath, &p.Size, &p.MtimeUnix, &p.Width, &p.Height, &broken, &p.SourceVersion, &p.ThumbSHA); err != nil {
				return nil, err
			}
			p.Broken = broken != 0
			a.Name = albumDisplayName(a.ID)
			albums = append(albums, a)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		sort.Slice(albums, func(i, j int) bool {
			left, right := strings.ToLower(albums[i].Name), strings.ToLower(albums[j].Name)
			if left == right {
				return albums[i].ID < albums[j].ID
			}
			return left < right
		})
		return albums, nil
	})
}
