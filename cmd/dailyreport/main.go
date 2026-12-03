// Command dailyreport emails easy-ig's usage for one UTC day: requests per
// endpoint and caller, lookup outcomes, measured proxy bandwidth, and a
// seven-day trend. Days are UTC so the numbers line up with Bright Data's
// dashboard.
//
// It runs from the easy-ig directory (systemd timer easy-ig-report.timer) and
// reads, besides .env:
//
//	REPORT_EMAIL_TO    recipients, comma separated (required to send)
//	SMTP_ENV_FILE      a .env holding SMTP_HOST/PORT/FROM/USER/PASS/SSL, e.g.
//	                   goblock's, so the credential lives in one place; SMTP_*
//	                   in the environment are used when it is unset
//	REQLOG_DB          request log (default /home/ubuntu/volume/easy-ig/reqlog.db)
//	USAGE_DB           proxy/lookup counters (default …/usage.db)
//	NOTFOUND_CACHE_DB  not-found cache (default …/notfound.db)
//
// Usage:
//
//	easy-ig-report                    # yesterday (UTC), send
//	easy-ig-report -day 2026-12-02    # that day
//	easy-ig-report -dry-run           # print the text version, store and send nothing
//	easy-ig-report -day … -store-only # store for the dashboard, no email (backfill)
//
// Every report that is not a dry run is stored (package reportstore) and shown
// in the dashboard at /logs/reports.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"html"
	"log"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"gitlab.com/ariefhidayatulloh/easy-ig/reportstore"
	_ "modernc.org/sqlite"
)

const volume = "/home/ubuntu/volume/easy-ig/"

func main() {
	dayFlag := flag.String("day", "", "UTC day YYYY-MM-DD (default: yesterday UTC)")
	dryRun := flag.Bool("dry-run", false, "print the report instead of emailing it")
	toFlag := flag.String("to", "", "override REPORT_EMAIL_TO")
	storeOnly := flag.Bool("store-only", false, "store the report for the dashboard but send no email (backfill); days with no requests are skipped")
	flag.Parse()

	_ = godotenv.Load() // .env in the working directory, like the server

	day := time.Now().UTC().AddDate(0, 0, -1)
	if *dayFlag != "" {
		d, err := time.Parse("2006-01-02", *dayFlag)
		if err != nil {
			log.Fatalf("bad -day %q: %v", *dayFlag, err)
		}
		day = d
	}
	day = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)

	r, err := build(day)
	if err != nil {
		log.Fatal(err)
	}
	if *dryRun {
		fmt.Println(r.subject)
		fmt.Println()
		fmt.Println(r.text)
		return
	}

	dayStr := day.Format("2006-01-02")
	if *storeOnly && r.total == 0 {
		log.Printf("%s: no requests, not stored", dayStr)
		return
	}
	store, err := reportstore.Open(reportstore.Path())
	if err != nil {
		log.Fatal("reportstore: ", err)
	}
	defer store.Close()
	if err := store.Save(reportstore.Report{Day: dayStr, Subject: r.subject, HTML: r.html, Text: r.text,
		Total: r.total, NotFound: r.notFound, Err5xx: r.err5xx, ProxyBytes: r.proxyBytes}); err != nil {
		log.Fatal("reportstore: save: ", err)
	}
	if *storeOnly {
		log.Printf("stored report for %s (no email)", dayStr)
		return
	}

	to := *toFlag
	if to == "" {
		to = os.Getenv("REPORT_EMAIL_TO")
	}
	if strings.TrimSpace(to) == "" {
		log.Fatal("REPORT_EMAIL_TO is not set")
	}
	if err := send(splitAddrs(to), r); err != nil {
		store.MarkSent(dayStr, 0, err)
		log.Fatal("send: ", err)
	}
	store.MarkSent(dayStr, len(splitAddrs(to)), nil)
	log.Printf("sent report for %s to %d recipient(s)", day.Format("2006-01-02"), len(splitAddrs(to)))
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func openDB(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	return sql.Open("sqlite", path+"?_pragma=busy_timeout(10000)")
}

// ---------------------------------------------------------------- data

type report struct {
	subject, text, html     string
	total, notFound, err5xx int64
	proxyBytes              int64 // -1 when not measured
}

type pathRow struct {
	path             string
	n, err5xx, avgMs int64
	notFound         int64
}

type callerRow struct {
	caller, plan               string
	n, notFound, err5xx, avgMs int64
}

type trendRow struct {
	day                 string
	n, notFound, err5xx int64
	proxyBytes          int64
	measured            bool
	lookups             int64
}

type section struct {
	title string
	head  []string
	rows  [][]string
	note  string
}

func build(day time.Time) (*report, error) {
	from := day.UnixMilli()
	to := day.AddDate(0, 0, 1).UnixMilli()
	dayStr := day.Format("2006-01-02")

	rl, err := openDB(env("REQLOG_DB", volume+"reqlog.db"))
	if err != nil {
		return nil, fmt.Errorf("reqlog: %w", err)
	}
	defer rl.Close()

	// Totals.
	var total, e5xx, e401, avgMs int64
	if err := rl.QueryRow(`SELECT count(*), coalesce(sum(status>=500),0), coalesce(sum(status=401),0), CAST(coalesce(avg(dur_ms),0) AS INTEGER)
		FROM requests WHERE ts >= ? AND ts < ?`, from, to).Scan(&total, &e5xx, &e401, &avgMs); err != nil {
		return nil, err
	}

	// /username latency percentiles.
	var unameN int64
	rl.QueryRow(`SELECT count(*) FROM requests WHERE path='/username' AND ts >= ? AND ts < ?`, from, to).Scan(&unameN)
	pct := func(p float64) int64 {
		if unameN == 0 {
			return 0
		}
		var v int64
		rl.QueryRow(`SELECT dur_ms FROM requests WHERE path='/username' AND ts >= ? AND ts < ? ORDER BY dur_ms LIMIT 1 OFFSET ?`,
			from, to, int64(float64(unameN-1)*p)).Scan(&v)
		return v
	}
	p50, p95 := pct(0.50), pct(0.95)

	// Per endpoint. A /username "not found" answer is a ~100-byte JSON body.
	var paths []pathRow
	rows, err := rl.Query(`SELECT path, count(*), coalesce(sum(status>=500),0), CAST(coalesce(avg(dur_ms),0) AS INTEGER),
		coalesce(sum(path='/username' AND status=200 AND resp_bytes<200),0)
		FROM requests WHERE ts >= ? AND ts < ? GROUP BY path ORDER BY count(*) DESC`, from, to)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p pathRow
		rows.Scan(&p.path, &p.n, &p.err5xx, &p.avgMs, &p.notFound)
		paths = append(paths, p)
	}
	rows.Close()

	// Per caller (RapidAPI user), top 10.
	var callers []callerRow
	rows, err = rl.Query(`SELECT caller, plan, count(*),
		coalesce(sum(path='/username' AND status=200 AND resp_bytes<200),0),
		coalesce(sum(status>=500),0), CAST(coalesce(avg(dur_ms),0) AS INTEGER)
		FROM requests WHERE ts >= ? AND ts < ? GROUP BY caller, plan ORDER BY count(*) DESC LIMIT 10`, from, to)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c callerRow
		rows.Scan(&c.caller, &c.plan, &c.n, &c.notFound, &c.err5xx, &c.avgMs)
		callers = append(callers, c)
	}
	rows.Close()

	// Busiest hour (UTC).
	var peakHour string
	var peakN int64
	rl.QueryRow(`SELECT strftime('%H', ts/1000, 'unixepoch') h, count(*) n FROM requests
		WHERE ts >= ? AND ts < ? GROUP BY h ORDER BY n DESC LIMIT 1`, from, to).Scan(&peakHour, &peakN)

	// Usage counters (measured proxy bytes, lookup outcomes).
	usage := map[string]map[string]int64{} // day -> name -> value
	if ud, err := openDB(env("USAGE_DB", volume+"usage.db")); err == nil {
		defer ud.Close()
		first := day.AddDate(0, 0, -7).Format("2006-01-02")
		if rows, err := ud.Query(`SELECT day, name, value FROM counters WHERE day >= ? AND day <= ?`, first, dayStr); err == nil {
			for rows.Next() {
				var d, n string
				var v int64
				rows.Scan(&d, &n, &v)
				if usage[d] == nil {
					usage[d] = map[string]int64{}
				}
				usage[d][n] = v
			}
			rows.Close()
		}
	}
	u := usage[dayStr]

	// Proxy per source.
	type src struct{ in, out, conns, reqs int64 }
	sources := map[string]*src{}
	var proxyTotal int64
	for name, v := range u {
		parts := strings.Split(name, ".")
		if len(parts) != 3 || parts[0] != "proxy" {
			continue
		}
		s := sources[parts[1]]
		if s == nil {
			s = &src{}
			sources[parts[1]] = s
		}
		switch parts[2] {
		case "bytes_in":
			s.in = v
			proxyTotal += v
		case "bytes_out":
			s.out = v
			proxyTotal += v
		case "conns":
			s.conns = v
		case "http_reqs":
			s.reqs = v
		}
	}

	// Seven-day trend (including the report day).
	var trend []trendRow
	for i := 6; i >= 0; i-- {
		d := day.AddDate(0, 0, -i)
		t := trendRow{day: d.Format("2006-01-02")}
		rl.QueryRow(`SELECT count(*), coalesce(sum(path='/username' AND status=200 AND resp_bytes<200),0), coalesce(sum(status>=500),0)
			FROM requests WHERE ts >= ? AND ts < ?`, d.UnixMilli(), d.AddDate(0, 0, 1).UnixMilli()).Scan(&t.n, &t.notFound, &t.err5xx)
		if du, ok := usage[t.day]; ok {
			for name, v := range du {
				if strings.HasPrefix(name, "proxy.") && (strings.HasSuffix(name, ".bytes_in") || strings.HasSuffix(name, ".bytes_out")) {
					t.proxyBytes += v
					t.measured = true
				}
			}
			t.lookups = du["lookup.total"]
		}
		trend = append(trend, t)
	}

	// Not-found cache size.
	var nfCached int64 = -1
	if nd, err := openDB(env("NOTFOUND_CACHE_DB", volume+"notfound.db")); err == nil {
		defer nd.Close()
		ttl := 24 * time.Hour
		if d, err := time.ParseDuration(os.Getenv("NOTFOUND_CACHE_TTL")); err == nil && d > 0 {
			ttl = d
		}
		nd.QueryRow(`SELECT count(*) FROM notfound WHERE ts >= ?`, time.Now().Add(-ttl).Unix()).Scan(&nfCached)
	}

	// ------------------------------------------------------------ sections
	var secs []section

	nfUser := int64(0)
	for _, p := range paths {
		nfUser += p.notFound
	}
	summary := section{title: "Ringkasan", head: []string{"Metrik", "Nilai"}}
	summary.rows = [][]string{
		{"Total request", num(total) + delta(total, prevN(trend))},
		{"/username: \"tidak ada\" (≈)", fmt.Sprintf("%s (%s)", num(nfUser), pctStr(nfUser, unameN))},
		{"Error 5xx", num(e5xx)},
		{"Ditolak 401 (tanpa secret)", num(e401)},
		{"Latensi rata-rata (semua)", ms(avgMs)},
		{"Latensi /username p50 / p95", ms(p50) + " / " + ms(p95)},
		{"Jam tersibuk (UTC)", fmt.Sprintf("%s:00 (%s request)", peakHour, num(peakN))},
	}
	if u != nil {
		summary.rows = append(summary.rows, []string{"Bandwidth proxy (terukur)", bytesStr(proxyTotal) + deltaBytes(proxyTotal, trend)})
	} else {
		summary.rows = append(summary.rows, []string{"Bandwidth proxy", "belum terukur untuk hari ini"})
	}
	secs = append(secs, summary)

	if u != nil {
		ps := section{title: "Proxy (Bright Data) — diukur dari koneksi ke proxy",
			head: []string{"Sumber", "Data", "Masuk", "Keluar", "Koneksi", "HTTP req"}}
		names := make([]string, 0, len(sources))
		for n := range sources {
			names = append(names, n)
		}
		sort.Slice(names, func(i, j int) bool {
			return sources[names[i]].in+sources[names[i]].out > sources[names[j]].in+sources[names[j]].out
		})
		for _, n := range names {
			s := sources[n]
			reqs := "–"
			if s.reqs > 0 {
				reqs = num(s.reqs)
			}
			ps.rows = append(ps.rows, []string{n, bytesStr(s.in + s.out), bytesStr(s.in), bytesStr(s.out), num(s.conns), reqs})
		}
		fetched := u["lookup.fetched_found"] + u["lookup.fetched_notfound"] + u["lookup.fetch_error"]
		if fetched > 0 && sources["profilepage"] != nil {
			ps.note = fmt.Sprintf("Rata-rata per lookup yang mengambil halaman IG: %s. Termasuk overhead TLS; dashboard Bright Data bisa sedikit berbeda. rakit-invest (Yahoo) memakai zone yang sama tapi tidak dihitung di sini.",
				bytesStr((sources["profilepage"].in+sources["profilepage"].out)/fetched))
		}
		secs = append(secs, ps)

		ls := section{title: "Hasil lookup /username", head: []string{"Hasil", "Jumlah"}}
		for _, k := range []struct{ key, label string }{
			{"lookup.total", "Total lookup"},
			{"lookup.mem_cache_hit", "Dari cache memori (10 menit)"},
			{"lookup.notfound_cache_hit", "Dari cache \"tidak ada\" (24 jam)"},
			{"lookup.fetched_found", "Diambil, profil ada"},
			{"lookup.fetched_notfound", "Diambil, tidak ada"},
			{"lookup.shell_notfound", "  …di antaranya dari halaman shell"},
			{"lookup.fetch_error", "Gagal (diblokir/timeout)"},
			{"lookup.invalid_username", "Username tidak valid"},
		} {
			ls.rows = append(ls.rows, []string{k.label, num(u[k.key])})
		}
		if nfCached >= 0 {
			ls.note = fmt.Sprintf("Isi cache \"tidak ada\" saat laporan dibuat: %s username.", num(nfCached))
		}
		secs = append(secs, ls)
	}

	es := section{title: "Per endpoint", head: []string{"Endpoint", "Request", "5xx", "Rata-rata"}}
	for _, p := range paths {
		es.rows = append(es.rows, []string{p.path, num(p.n), num(p.err5xx), ms(p.avgMs)})
	}
	secs = append(secs, es)

	cs := section{title: "Pemanggil teratas (RapidAPI)", head: []string{"Pemanggil", "Paket", "Request", "\"Tidak ada\"", "5xx", "Rata-rata"}}
	for _, c := range callers {
		cs.rows = append(cs.rows, []string{maskCaller(c.caller), dash(c.plan), num(c.n), fmt.Sprintf("%s (%s)", num(c.notFound), pctStr(c.notFound, c.n)), num(c.err5xx), ms(c.avgMs)})
	}
	cs.note = "Nama pemanggil disamarkan (4 huruf pertama)."
	secs = append(secs, cs)

	ts := section{title: "Tren 7 hari (UTC)", head: []string{"Hari", "Request", "\"Tidak ada\"", "5xx", "Proxy"}}
	for _, t := range trend {
		proxy := "–"
		if t.measured {
			proxy = bytesStr(t.proxyBytes)
		}
		ts.rows = append(ts.rows, []string{t.day, num(t.n), num(t.notFound), num(t.err5xx), proxy})
	}
	ts.note = "\"Tidak ada\" ≈ jawaban \"Username not exist\" (badan respons < 200 byte). Proxy \"–\" = belum diukur."
	secs = append(secs, ts)

	subject := fmt.Sprintf("easy-ig %s (UTC): %s request", dayStr, num(total))
	if u != nil {
		subject += ", proxy " + bytesStr(proxyTotal)
	}
	proxyBytes := int64(-1)
	if u != nil {
		proxyBytes = proxyTotal
	}
	return &report{subject: subject, text: renderText(dayStr, secs), html: renderHTML(dayStr, secs),
		total: total, notFound: nfUser, err5xx: e5xx, proxyBytes: proxyBytes}, nil
}

func prevN(trend []trendRow) int64 {
	if len(trend) < 2 {
		return -1
	}
	return trend[len(trend)-2].n
}

func delta(cur, prev int64) string {
	if prev <= 0 {
		return ""
	}
	return fmt.Sprintf(" (%+.0f%% vs kemarin)", float64(cur-prev)*100/float64(prev))
}

func deltaBytes(cur int64, trend []trendRow) string {
	if len(trend) < 2 || !trend[len(trend)-2].measured || trend[len(trend)-2].proxyBytes == 0 {
		return ""
	}
	prev := trend[len(trend)-2].proxyBytes
	return fmt.Sprintf(" (%+.0f%% vs kemarin)", float64(cur-prev)*100/float64(prev))
}

// ---------------------------------------------------------------- format

func num(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

func bytesStr(n int64) string {
	f := float64(n)
	switch {
	case f >= 1<<30:
		return fmt.Sprintf("%.2f GB", f/(1<<30))
	case f >= 1<<20:
		return fmt.Sprintf("%.1f MB", f/(1<<20))
	case f >= 1<<10:
		return fmt.Sprintf("%.0f KB", f/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func ms(v int64) string {
	if v >= 1000 {
		return fmt.Sprintf("%.1f s", float64(v)/1000)
	}
	return fmt.Sprintf("%d ms", v)
}

func pctStr(part, whole int64) string {
	if whole == 0 {
		return "0%"
	}
	return fmt.Sprintf("%.0f%%", float64(part)*100/float64(whole))
}

func maskCaller(c string) string {
	if c == "" {
		return "(tanpa RapidAPI)"
	}
	r := []rune(c)
	if len(r) <= 4 {
		return string(r[:1]) + "…"
	}
	return string(r[:4]) + "…"
}

func dash(s string) string {
	if s == "" {
		return "–"
	}
	return s
}

func renderText(day string, secs []section) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Laporan harian easy-ig — %s (UTC)\n", day)
	for _, s := range secs {
		fmt.Fprintf(&b, "\n== %s\n", s.title)
		widths := make([]int, len(s.head))
		for i, h := range s.head {
			widths[i] = len([]rune(h))
		}
		for _, r := range s.rows {
			for i, c := range r {
				if l := len([]rune(c)); l > widths[i] {
					widths[i] = l
				}
			}
		}
		line := func(cells []string) {
			for i, c := range cells {
				fmt.Fprintf(&b, "%-*s  ", widths[i], c)
			}
			b.WriteString("\n")
		}
		line(s.head)
		for _, r := range s.rows {
			line(r)
		}
		if s.note != "" {
			fmt.Fprintf(&b, "%s\n", s.note)
		}
	}
	return b.String()
}

func renderHTML(day string, secs []section) string {
	var b strings.Builder
	b.WriteString(`<!DOCTYPE html><html><body style="font-family:-apple-system,Segoe UI,Roboto,Arial,sans-serif;color:#1f2328;font-size:14px;max-width:760px">`)
	fmt.Fprintf(&b, `<h2 style="margin:0 0 4px">Laporan harian easy-ig</h2><div style="color:#57606a;margin-bottom:16px">%s (UTC) · dibuat %s UTC</div>`,
		html.EscapeString(day), time.Now().UTC().Format("2006-01-02 15:04"))
	for _, s := range secs {
		fmt.Fprintf(&b, `<h3 style="margin:20px 0 6px;font-size:15px">%s</h3>`, html.EscapeString(s.title))
		b.WriteString(`<table cellpadding="6" cellspacing="0" style="border-collapse:collapse;width:100%;font-size:13px">`)
		b.WriteString(`<tr>`)
		for i, h := range s.head {
			align := "left"
			if i > 0 {
				align = "right"
			}
			fmt.Fprintf(&b, `<th style="text-align:%s;border-bottom:2px solid #d0d7de;background:#f6f8fa">%s</th>`, align, html.EscapeString(h))
		}
		b.WriteString(`</tr>`)
		for _, r := range s.rows {
			b.WriteString(`<tr>`)
			for i, c := range r {
				align := "left"
				if i > 0 {
					align = "right"
				}
				fmt.Fprintf(&b, `<td style="text-align:%s;border-bottom:1px solid #eaeef2;font-variant-numeric:tabular-nums">%s</td>`, align, html.EscapeString(c))
			}
			b.WriteString(`</tr>`)
		}
		b.WriteString(`</table>`)
		if s.note != "" {
			fmt.Fprintf(&b, `<div style="color:#57606a;font-size:12px;margin-top:4px">%s</div>`, html.EscapeString(s.note))
		}
	}
	b.WriteString(`<p style="color:#8c959f;font-size:12px;margin-top:24px">Dikirim oleh easy-ig-report.timer di arief-x.`)
	if u := os.Getenv("REPORT_DASHBOARD_URL"); u != "" {
		fmt.Fprintf(&b, ` Riwayat laporan: <a href="%s">%s</a>`, html.EscapeString(u), html.EscapeString(u))
	}
	b.WriteString(`</p></body></html>`)
	return b.String()
}

// ---------------------------------------------------------------- email

type smtpConf struct {
	host, port, user, pass string
	from                   *mail.Address
	ssl                    bool
}

func loadSMTP() (*smtpConf, error) {
	get := os.Getenv
	if f := os.Getenv("SMTP_ENV_FILE"); f != "" {
		m, err := godotenv.Read(f)
		if err != nil {
			return nil, fmt.Errorf("SMTP_ENV_FILE: %w", err)
		}
		get = func(k string) string { return m[k] }
	}
	c := &smtpConf{
		host: strings.TrimSpace(get("SMTP_HOST")),
		port: strings.TrimSpace(get("SMTP_PORT")),
		user: strings.TrimSpace(get("SMTP_USER")),
		pass: get("SMTP_PASS"),
	}
	if c.host == "" {
		return nil, fmt.Errorf("SMTP_HOST is not set")
	}
	if c.port == "" {
		c.port = "465"
	}
	ssl := strings.ToLower(strings.TrimSpace(get("SMTP_SSL")))
	c.ssl = ssl == "true" || ssl == "1" || ssl == "yes"
	from, err := mail.ParseAddress(strings.TrimSpace(get("SMTP_FROM")))
	if err != nil {
		return nil, fmt.Errorf("SMTP_FROM: %w", err)
	}
	from.Name = "easy-ig report"
	c.from = from
	return c, nil
}

func splitAddrs(s string) []string {
	var out []string
	for _, a := range strings.Split(s, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

func send(to []string, r *report) error {
	c, err := loadSMTP()
	if err != nil {
		return err
	}
	for _, a := range to {
		if _, err := mail.ParseAddress(a); err != nil {
			return fmt.Errorf("bad recipient %q: %w", a, err)
		}
	}
	msg := buildMessage(c.from, to, r)

	addr := net.JoinHostPort(c.host, c.port)
	tlsConf := &tls.Config{ServerName: c.host}
	var cl *smtp.Client
	if c.ssl {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 30 * time.Second}, "tcp", addr, tlsConf)
		if err != nil {
			return err
		}
		if cl, err = smtp.NewClient(conn, c.host); err != nil {
			return err
		}
	} else {
		conn, err := net.DialTimeout("tcp", addr, 30*time.Second)
		if err != nil {
			return err
		}
		if cl, err = smtp.NewClient(conn, c.host); err != nil {
			return err
		}
		if ok, _ := cl.Extension("STARTTLS"); ok {
			if err := cl.StartTLS(tlsConf); err != nil {
				return err
			}
		}
	}
	defer cl.Close()
	if c.user != "" {
		if err := cl.Auth(smtp.PlainAuth("", c.user, c.pass, c.host)); err != nil {
			return fmt.Errorf("auth: %w", err)
		}
	}
	if err := cl.Mail(c.from.Address); err != nil {
		return err
	}
	for _, a := range to {
		if err := cl.Rcpt(a); err != nil {
			return fmt.Errorf("rcpt: %w", err)
		}
	}
	w, err := cl.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return cl.Quit()
}

func buildMessage(from *mail.Address, to []string, r *report) []byte {
	rnd := make([]byte, 12)
	rand.Read(rnd)
	boundary := "easyig-" + hex.EncodeToString(rnd)
	domain := "easy-ig.local"
	if i := strings.LastIndex(from.Address, "@"); i >= 0 {
		domain = from.Address[i+1:]
	}

	var b bytes.Buffer
	fmt.Fprintf(&b, "From: %s\r\n", from.String())
	fmt.Fprintf(&b, "To: %s\r\n", strings.Join(to, ", "))
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", r.subject))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%s@%s>\r\n", hex.EncodeToString(rnd), domain)
	b.WriteString("MIME-Version: 1.0\r\n")
	fmt.Fprintf(&b, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", boundary)
	part := func(ctype, body string) {
		fmt.Fprintf(&b, "--%s\r\nContent-Type: %s; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n", boundary, ctype)
		enc := base64.StdEncoding.EncodeToString([]byte(body))
		for len(enc) > 76 {
			b.WriteString(enc[:76] + "\r\n")
			enc = enc[76:]
		}
		b.WriteString(enc + "\r\n")
	}
	part("text/plain", r.text)
	part("text/html", r.html)
	fmt.Fprintf(&b, "--%s--\r\n", boundary)
	return b.Bytes()
}
