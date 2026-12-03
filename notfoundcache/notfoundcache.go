// Package notfoundcache remembers Instagram usernames that do not exist, on
// disk, so a repeat lookup is answered without any proxy fetch.
//
// Nonexistent usernames are most of the /username traffic, and each one costs
// proxy bandwidth to confirm. The in-memory bigcache only keeps entries for 10
// minutes and is lost on restart; this store keeps them for NOTFOUND_CACHE_TTL
// (default 24h) in a small SQLite file (NOTFOUND_CACHE_DB, default
// /home/ubuntu/volume/easy-ig/notfound.db).
//
// Every failure is logged and degrades to "not cached": the cache must never
// make a lookup fail.
package notfoundcache

import (
	"database/sql"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // same pure-Go driver as reqlog
)

const (
	defaultPath = "/home/ubuntu/volume/easy-ig/notfound.db"
	defaultTTL  = 24 * time.Hour
)

var (
	once sync.Once
	db   *sql.DB
	ttl  = defaultTTL
)

func open() {
	path := os.Getenv("NOTFOUND_CACHE_DB")
	if path == "" {
		path = defaultPath
	}
	if v := os.Getenv("NOTFOUND_CACHE_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			ttl = d
		} else {
			log.Println("notfoundcache: bad NOTFOUND_CACHE_TTL, using", defaultTTL)
		}
	}

	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	d, err := sql.Open("sqlite", dsn)
	if err != nil {
		log.Println("notfoundcache: open failed, cache disabled:", err)
		return
	}
	if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS notfound (
		username TEXT PRIMARY KEY,
		ts       INTEGER NOT NULL -- unix seconds when it was last confirmed missing
	)`); err != nil {
		log.Println("notfoundcache: schema failed, cache disabled:", err)
		d.Close()
		return
	}
	db = d
	log.Println("notfoundcache: enabled at", path, "ttl", ttl)

	go func() {
		for range time.Tick(time.Hour) {
			cutoff := time.Now().Add(-ttl).Unix()
			if _, err := db.Exec(`DELETE FROM notfound WHERE ts < ?`, cutoff); err != nil {
				log.Println("notfoundcache: prune failed:", err)
			}
		}
	}()
}

// Instagram usernames are case-insensitive.
func key(username string) string { return strings.ToLower(strings.TrimSpace(username)) }

// Has reports whether username was confirmed nonexistent within the TTL.
func Has(username string) bool {
	once.Do(open)
	if db == nil {
		return false
	}
	var ts int64
	err := db.QueryRow(`SELECT ts FROM notfound WHERE username = ?`, key(username)).Scan(&ts)
	if err == sql.ErrNoRows {
		return false
	}
	if err != nil {
		log.Println("notfoundcache: read failed:", err)
		return false
	}
	return time.Since(time.Unix(ts, 0)) < ttl
}

// Add records username as nonexistent now.
func Add(username string) {
	once.Do(open)
	if db == nil {
		return
	}
	if _, err := db.Exec(
		`INSERT INTO notfound (username, ts) VALUES (?, ?)
		 ON CONFLICT(username) DO UPDATE SET ts = excluded.ts`,
		key(username), time.Now().Unix(),
	); err != nil {
		log.Println("notfoundcache: write failed:", err)
	}
}
