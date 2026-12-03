// Package usagestats counts what easy-ig spends, per UTC day, so the daily
// report (cmd/dailyreport) can show it next to the request log.
//
//   - Proxy bandwidth is measured, not estimated: DialContext wraps the TCP
//     connection to the proxy, so every byte of the CONNECT tunnel (TLS
//     included) is counted. That is what Bright Data bills.
//   - Lookup outcomes (found, not found, cache hits) are plain counters.
//
// Counters live in memory and are added to SQLite (USAGE_DB, default
// /home/ubuntu/volume/easy-ig/usage.db) every minute and on Flush. Days are
// UTC, the same days Bright Data's dashboard shows. Any failure is logged and
// never affects a request.
package usagestats

import (
	"context"
	"database/sql"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // same pure-Go driver as reqlog
)

const defaultPath = "/home/ubuntu/volume/easy-ig/usage.db"

// Schema is the counters table, shared with cmd/dailyreport.
const Schema = `CREATE TABLE IF NOT EXISTS counters (
	day   TEXT    NOT NULL, -- UTC, YYYY-MM-DD
	name  TEXT    NOT NULL, -- e.g. proxy.profilepage.bytes_in, lookup.found
	value INTEGER NOT NULL,
	PRIMARY KEY (day, name)
)`

var (
	mu       sync.Mutex
	counters = map[string]*int64{}

	once sync.Once
	db   *sql.DB
)

func counter(name string) *int64 {
	mu.Lock()
	defer mu.Unlock()
	c, ok := counters[name]
	if !ok {
		c = new(int64)
		counters[name] = c
	}
	return c
}

// Add adds n to the named counter for today (UTC).
func Add(name string, n int64) {
	once.Do(start)
	atomic.AddInt64(counter(name), n)
}

// Inc adds one to the named counter.
func Inc(name string) { Add(name, 1) }

func start() {
	path := os.Getenv("USAGE_DB")
	if path == "" {
		path = defaultPath
	}
	d, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		log.Println("usagestats: open failed, not persisting:", err)
		return
	}
	if _, err := d.Exec(Schema); err != nil {
		log.Println("usagestats: schema failed, not persisting:", err)
		d.Close()
		return
	}
	db = d
	log.Println("usagestats: recording to", path)
	go func() {
		for range time.Tick(time.Minute) {
			Flush()
		}
	}()
}

// Flush adds the in-memory counters to today's (UTC) rows and resets them.
// Call it on shutdown so the last minute is not lost.
func Flush() {
	if db == nil {
		return
	}
	day := time.Now().UTC().Format("2006-01-02")
	mu.Lock()
	snapshot := make(map[string]int64, len(counters))
	for name, c := range counters {
		if v := atomic.SwapInt64(c, 0); v != 0 {
			snapshot[name] = v
		}
	}
	mu.Unlock()
	if len(snapshot) == 0 {
		return
	}
	tx, err := db.Begin()
	if err != nil {
		log.Println("usagestats: flush failed:", err)
		restore(snapshot)
		return
	}
	for name, v := range snapshot {
		if _, err := tx.Exec(`INSERT INTO counters (day, name, value) VALUES (?, ?, ?)
			ON CONFLICT(day, name) DO UPDATE SET value = value + excluded.value`, day, name, v); err != nil {
			tx.Rollback()
			log.Println("usagestats: flush failed:", err)
			restore(snapshot)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		log.Println("usagestats: flush failed:", err)
		restore(snapshot)
	}
}

// restore puts unflushed values back so the next flush retries them.
func restore(snapshot map[string]int64) {
	for name, v := range snapshot {
		atomic.AddInt64(counter(name), v)
	}
}

// DialContext returns a dialer for an http.Transport that counts the bytes and
// connections of the proxy tunnel under proxy.<source>.*. Set it on a
// Transport whose Proxy is the paid proxy.
func DialContext(source string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	in := "proxy." + source + ".bytes_in"
	out := "proxy." + source + ".bytes_out"
	conns := "proxy." + source + ".conns"
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := d.DialContext(ctx, network, addr)
		if err != nil {
			Inc("proxy." + source + ".dial_errors")
			return nil, err
		}
		Inc(conns)
		return &countingConn{Conn: c, in: counter(in), out: counter(out)}, nil
	}
}

type countingConn struct {
	net.Conn
	in, out *int64
}

func (c *countingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	atomic.AddInt64(c.in, int64(n))
	return n, err
}

func (c *countingConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	atomic.AddInt64(c.out, int64(n))
	return n, err
}
