// Package reportstore keeps every daily usage report (cmd/dailyreport) so the
// dashboard can show the history at /logs/reports, beyond the request log's
// retention window. Reports live in the usage database (USAGE_DB), one row
// per UTC day; re-running a day replaces its row.
package reportstore

import (
	"database/sql"
	"errors"
	"os"
	"time"

	_ "modernc.org/sqlite"
)

const defaultPath = "/home/ubuntu/volume/easy-ig/usage.db"

const schema = `CREATE TABLE IF NOT EXISTS reports (
	day         TEXT PRIMARY KEY,           -- UTC, YYYY-MM-DD
	subject     TEXT    NOT NULL,
	html        TEXT    NOT NULL,
	text        TEXT    NOT NULL,
	total       INTEGER NOT NULL DEFAULT 0, -- requests that day
	not_found   INTEGER NOT NULL DEFAULT 0, -- /username "not exist" answers (approx.)
	err5xx      INTEGER NOT NULL DEFAULT 0,
	proxy_bytes INTEGER NOT NULL DEFAULT -1,-- measured proxy bytes; -1 = not measured
	created_at  INTEGER NOT NULL,           -- unix seconds
	sent_at     INTEGER NOT NULL DEFAULT 0, -- unix seconds; 0 = not emailed
	recipients  INTEGER NOT NULL DEFAULT 0,
	send_error  TEXT    NOT NULL DEFAULT ''
)`

// Report is one stored day.
type Report struct {
	Day        string
	Subject    string
	HTML       string
	Text       string
	Total      int64
	NotFound   int64
	Err5xx     int64
	ProxyBytes int64 // -1 when not measured
	CreatedAt  time.Time
	SentAt     time.Time // zero when not emailed
	Recipients int
	SendError  string
}

// Store is the reports table.
type Store struct{ db *sql.DB }

// Path is USAGE_DB or the default.
func Path() string {
	if p := os.Getenv("USAGE_DB"); p != "" {
		return p
	}
	return defaultPath
}

// Open opens (and creates) the reports table at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Save stores r for its day, replacing an earlier run of the same day. The
// send status is reset: call MarkSent after emailing.
func (s *Store) Save(r Report) error {
	_, err := s.db.Exec(`INSERT INTO reports (day, subject, html, text, total, not_found, err5xx, proxy_bytes, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(day) DO UPDATE SET subject=excluded.subject, html=excluded.html, text=excluded.text,
			total=excluded.total, not_found=excluded.not_found, err5xx=excluded.err5xx,
			proxy_bytes=excluded.proxy_bytes, created_at=excluded.created_at,
			sent_at=0, recipients=0, send_error=''`,
		r.Day, r.Subject, r.HTML, r.Text, r.Total, r.NotFound, r.Err5xx, r.ProxyBytes, time.Now().Unix())
	return err
}

// MarkSent records the outcome of emailing day's report.
func (s *Store) MarkSent(day string, recipients int, sendErr error) error {
	if sendErr != nil {
		_, err := s.db.Exec(`UPDATE reports SET send_error=? WHERE day=?`, sendErr.Error(), day)
		return err
	}
	_, err := s.db.Exec(`UPDATE reports SET sent_at=?, recipients=?, send_error='' WHERE day=?`, time.Now().Unix(), recipients, day)
	return err
}

// List returns every stored day, newest first, without the bodies.
func (s *Store) List() ([]Report, error) {
	rows, err := s.db.Query(`SELECT day, subject, total, not_found, err5xx, proxy_bytes, created_at, sent_at, recipients, send_error
		FROM reports ORDER BY day DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Report
	for rows.Next() {
		var r Report
		var created, sent int64
		if err := rows.Scan(&r.Day, &r.Subject, &r.Total, &r.NotFound, &r.Err5xx, &r.ProxyBytes, &created, &sent, &r.Recipients, &r.SendError); err != nil {
			return nil, err
		}
		r.CreatedAt = time.Unix(created, 0)
		if sent > 0 {
			r.SentAt = time.Unix(sent, 0)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ErrNotFound means no report is stored for that day.
var ErrNotFound = errors.New("reportstore: no report for that day")

// Get returns one day's report with its bodies.
func (s *Store) Get(day string) (Report, error) {
	var r Report
	var created, sent int64
	err := s.db.QueryRow(`SELECT day, subject, html, text, total, not_found, err5xx, proxy_bytes, created_at, sent_at, recipients, send_error
		FROM reports WHERE day=?`, day).Scan(&r.Day, &r.Subject, &r.HTML, &r.Text, &r.Total, &r.NotFound, &r.Err5xx, &r.ProxyBytes, &created, &sent, &r.Recipients, &r.SendError)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	r.CreatedAt = time.Unix(created, 0)
	if sent > 0 {
		r.SentAt = time.Unix(sent, 0)
	}
	return r, nil
}
