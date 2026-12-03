package reqlog

import (
	"errors"
	"net/http"
	"time"

	"gitlab.com/ariefhidayatulloh/easy-ig/reportstore"
)

// SetReports enables the Reports pages, which show the daily usage reports
// that cmd/dailyreport stores. Without it the pages say they are off.
func (d *Dashboard) SetReports(s *reportstore.Store) { d.reports = s }

// reportDay reads and validates the ?day= parameter (UTC, YYYY-MM-DD).
func reportDay(r *http.Request) (string, bool) {
	day := r.URL.Query().Get("day")
	if _, err := time.Parse("2006-01-02", day); err != nil {
		return "", false
	}
	return day, true
}

func (d *Dashboard) handleReports(w http.ResponseWriter, r *http.Request) {
	data := map[string]any{"Prefix": d.prefix}
	if d.reports == nil {
		data["Error"] = "Report history is not enabled on this server."
		d.render(w, "reports.html", data)
		return
	}
	list, err := d.reports.List()
	if err != nil {
		data["Error"] = err.Error()
	}
	var maxTotal, maxProxy int64
	for _, rep := range list {
		maxTotal = max(maxTotal, rep.Total)
		maxProxy = max(maxProxy, rep.ProxyBytes)
	}
	data["Reports"] = list
	data["MaxTotal"] = maxTotal
	data["MaxProxy"] = maxProxy
	d.render(w, "reports.html", data)
}

func (d *Dashboard) handleReport(w http.ResponseWriter, r *http.Request) {
	day, ok := reportDay(r)
	if !ok || d.reports == nil {
		http.NotFound(w, r)
		return
	}
	rep, err := d.reports.Get(day)
	if errors.Is(err, reportstore.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	rep.HTML, rep.Text = "", "" // the page frames /reports/raw instead
	d.render(w, "report.html", map[string]any{"Prefix": d.prefix, "Report": rep})
}

// handleReportRaw serves the stored email itself, framed by the report page.
// The email HTML is our own output, but it is still served with a CSP that
// allows no scripts or external loads, and may only be framed by this site.
func (d *Dashboard) handleReportRaw(w http.ResponseWriter, r *http.Request) {
	day, ok := reportDay(r)
	if !ok || d.reports == nil {
		http.NotFound(w, r)
		return
	}
	rep, err := d.reports.Get(day)
	if errors.Is(err, reportstore.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'self'")
	if r.URL.Query().Get("format") == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(rep.Text))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(rep.HTML))
}
