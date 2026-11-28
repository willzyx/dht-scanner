// Package store keeps discovered torrents in a SQLite database.
//
// The torrent table has columns only for what the database itself needs: an id that
// orders the torrents, the info hash it deduplicates on and the time it
// expires rows by. The description of a torrent, its name and files, is one
// protobuf message (see torrent.proto) in a blob.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver

	"dht-scanner/metadata"
)

const schema = `
create table if not exists torrent (
	id       integer primary key autoincrement,
	infohash blob    not null unique,
	found_at integer not null,
	data     blob    not null
);
create index if not exists torrent_found_at on torrent(found_at);

create table if not exists setting (
	key   text primary key,
	value text not null
);
`

// MaxLimit is the largest number of entries one listing returns.
const MaxLimit = 500

// Entry is one stored torrent.
type Entry struct {
	// ID grows with every torrent added, so it orders entries by discovery
	// and serves as the cursor for Before and After.
	ID       int64
	InfoHash [20]byte
	FoundAt  time.Time
	Name     string
	// Files holds the files that were kept, see metadata.MaxFiles. FileCount
	// and TotalSize cover all of the torrent's files.
	Files     []metadata.File
	FileCount int
	TotalSize int64
}

// Store is a database of torrents. It is safe for concurrent use.
type Store struct {
	db *sql.DB
	// write serialises writers. SQLite allows one at a time anyway; queueing
	// here is cheaper than colliding there. Readers are not held up: in WAL
	// mode they do not wait for a writer.
	write sync.Mutex

	has    *sql.Stmt
	insert *sql.Stmt
	get    *sql.Stmt
	latest *sql.Stmt
	before *sql.Stmt
	after  *sql.Stmt
	count  *sql.Stmt
	purge  *sql.Stmt

	getSetting *sql.Stmt
	setSetting *sql.Stmt
}

// Open opens the database file at path, creating it and its table if needed.
func Open(path string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	dsn := (&url.URL{Scheme: "file", Opaque: path, RawQuery: q.Encode()}).String()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	s := &Store{db: db}
	if err := s.init(); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: opening %s: %w", path, err)
	}
	return s, nil
}

func (s *Store) init() error {
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	const cols = "select id, infohash, found_at, data from torrent "
	for _, p := range []struct {
		stmt  **sql.Stmt
		query string
	}{
		{&s.has, "select 1 from torrent where infohash = ?"},
		{&s.insert, "insert or ignore into torrent (infohash, found_at, data) values (?, ?, ?)"},
		{&s.get, cols + "where infohash = ?"},
		{&s.latest, cols + "order by id desc limit ?"},
		{&s.before, cols + "where id < ? order by id desc limit ?"},
		{&s.after, cols + "where id > ? order by id asc limit ?"},
		{&s.count, "select count(*) from torrent"},
		{&s.purge, "delete from torrent where found_at < ?"},
		{&s.getSetting, "select value from setting where key = ?"},
		{&s.setSetting, "insert into setting (key, value) values (?, ?) on conflict(key) do update set value = excluded.value"},
	} {
		stmt, err := s.db.Prepare(p.query)
		if err != nil {
			return err
		}
		*p.stmt = stmt
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Has reports whether the torrent is stored. A database error counts as "not
// stored": the worst that follows is one metadata download too many.
func (s *Store) Has(infoHash [20]byte) bool {
	var one int
	return s.has.QueryRow(infoHash[:]).Scan(&one) == nil
}

// Add stores a torrent found at foundAt and reports whether it was new. A
// torrent that is already stored is left as it is.
func (s *Store) Add(infoHash [20]byte, foundAt time.Time, info *metadata.Info) (fresh bool, err error) {
	msg := &Torrent{
		Name:      info.Name,
		Files:     make([]*TorrentFile, len(info.Files)),
		FileCount: int64(info.FileCount),
		TotalSize: info.TotalSize,
	}
	for i, f := range info.Files {
		msg.Files[i] = &TorrentFile{Path: f.Path, Size: f.Size}
	}
	data, err := proto.Marshal(msg)
	if err != nil {
		return false, fmt.Errorf("store: %w", err)
	}

	s.write.Lock()
	defer s.write.Unlock()
	res, err := s.insert.Exec(infoHash[:], foundAt.Unix(), data)
	if err != nil {
		return false, fmt.Errorf("store: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Get returns the stored torrent, or nil if there is none.
func (s *Store) Get(ctx context.Context, infoHash [20]byte) (*Entry, error) {
	entries, err := s.query(ctx, s.get, infoHash[:])
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	return &entries[0], nil
}

// Latest returns the most recently found torrents, newest first.
func (s *Store) Latest(ctx context.Context, limit int) ([]Entry, error) {
	return s.query(ctx, s.latest, clamp(limit))
}

// Before returns torrents found before the one with the given id, newest
// first.
func (s *Store) Before(ctx context.Context, id int64, limit int) ([]Entry, error) {
	return s.query(ctx, s.before, id, clamp(limit))
}

// After returns torrents found after the one with the given id, oldest first,
// so that a caller following the list can take them in order.
func (s *Store) After(ctx context.Context, id int64, limit int) ([]Entry, error) {
	return s.query(ctx, s.after, id, clamp(limit))
}

// Count returns the number of stored torrents.
func (s *Store) Count(ctx context.Context) (int64, error) {
	var n int64
	err := s.count.QueryRowContext(ctx).Scan(&n)
	return n, err
}

// Purge deletes the torrents found before cutoff and returns how many there
// were.
func (s *Store) Purge(cutoff time.Time) (int64, error) {
	s.write.Lock()
	defer s.write.Unlock()
	res, err := s.purge.Exec(cutoff.Unix())
	if err != nil {
		return 0, fmt.Errorf("store: %w", err)
	}
	return res.RowsAffected()
}

// Setting returns the value stored under key; ok is false if there is none.
// Settings are the scanner's own switches, kept here so that they outlive a
// restart.
func (s *Store) Setting(ctx context.Context, key string) (value string, ok bool, err error) {
	err = s.getSetting.QueryRowContext(ctx, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store: %w", err)
	}
	return value, true, nil
}

// SetSetting stores value under key, replacing what was there.
func (s *Store) SetSetting(key, value string) error {
	s.write.Lock()
	defer s.write.Unlock()
	if _, err := s.setSetting.Exec(key, value); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

func (s *Store) query(ctx context.Context, stmt *sql.Stmt, args ...any) ([]Entry, error) {
	rows, err := stmt.QueryContext(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	defer rows.Close()

	var entries []Entry
	for rows.Next() {
		var (
			e        Entry
			infoHash []byte
			foundAt  int64
			data     []byte
		)
		if err := rows.Scan(&e.ID, &infoHash, &foundAt, &data); err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
		if len(infoHash) != len(e.InfoHash) {
			return nil, errors.New("store: stored info hash is not 20 bytes")
		}
		copy(e.InfoHash[:], infoHash)
		e.FoundAt = time.Unix(foundAt, 0).UTC()

		var msg Torrent
		if err := proto.Unmarshal(data, &msg); err != nil {
			return nil, fmt.Errorf("store: torrent %x: %w", infoHash, err)
		}
		e.Name = msg.GetName()
		e.Files = make([]metadata.File, len(msg.GetFiles()))
		var sum int64
		for i, f := range msg.GetFiles() {
			e.Files[i] = metadata.File{Path: f.GetPath(), Size: f.GetSize()}
			sum += f.GetSize()
		}
		e.FileCount, e.TotalSize = int(msg.GetFileCount()), msg.GetTotalSize()
		if e.FileCount == 0 {
			// A row from before the count was stored: it holds every file.
			e.FileCount, e.TotalSize = len(e.Files), sum
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func clamp(limit int) int {
	return min(max(limit, 1), MaxLimit)
}
