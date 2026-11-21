package performance

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"md-builder/server/store"
)

// The analysis routes: POST /api/performance/analyze generates one summary
// file from the current window and keeps it; GET /api/performance/summaries
// lists what has been generated; GET /api/performance/summaries/{id} and
// .../download hand the file back.
//
// An analysis REPLACES its predecessors: there is one summary file per site at
// a time, holding every case it could read (see handleAnalyze). The list route
// therefore normally returns zero or one entry — it is a list because the
// storage is a list, and because a caller that holds a download path keeps it
// working until the next analysis replaces it.
//
// The file is the product: the page downloads it, or uploads one back to chart
// it without touching the artifacts again. Nothing here depends on the live
// history response, so an analysis of an old window stays readable when the
// artifacts it came from are gone.

// analyzeInput is the body of POST /api/performance/analyze: the same window
// and environment selector the page uses, so "analyze what I am looking at" is
// one request with the page's own state.
type analyzeInput struct {
	Days          int   `json:"days"`
	EnvironmentID int64 `json:"environment"`
}

// handleAnalyze generates one summary file, replaces every previous analysis
// with it, and returns the new file's identity.
//
// Permission: an analysis replaces what the whole site sees, so it is limited
// to an administrator or to the owner of an environment — the people already
// trusted to run tests and change a machine. A reader may generate what it
// likes locally (the page can chart an uploaded file); it just cannot replace
// the site's.
func (s *Service) handleAnalyze(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if s.Writer == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "this server cannot store performance summaries",
		})
		return
	}
	user, ok := s.requireAnalyzer(w, r)
	if !ok {
		return
	}

	var in analyzeInput
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
	}
	days, problem := parseDays("")
	if in.Days > 0 {
		days, problem = parseDays(strconv.Itoa(in.Days))
	}
	if problem != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": problem})
		return
	}
	if in.EnvironmentID < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "environment must be an environment id"})
		return
	}
	// Scoping the analysis to one machine is a property of the analysis, not of
	// the permission: any analyzer may read any machine's measurements (the
	// history page already shows them site-wide).
	since := time.Now().AddDate(0, 0, -days)
	rec, sum, err := s.Analyze(r.Context(), Options{
		Since:         since,
		Repo:          s.siteRepo(),
		EnvironmentID: in.EnvironmentID,
	}, SummaryWindow{
		Days:          days,
		EnvironmentID: in.EnvironmentID,
	}, user.Username)
	if err != nil {
		log.Printf("performance analyze: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"summary":   toSummaryRefJSON(rec),
		"cases":     len(sum.Cases),
		"points":    rec.Points,
		"truncated": sum.Truncated,
	})
}

// requireAnalyzer resolves the caller and checks they may replace the site's
// analysis, writing the refusal itself. The rule mirrors the one every
// environment-mutating path applies (owner or administrator), stated here in
// the module's own terms so it does not import the API package.
func (s *Service) requireAnalyzer(w http.ResponseWriter, r *http.Request) (*store.User, bool) {
	if s.callers == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "this server has no account lookup wired for analyses",
		})
		return nil, false
	}
	user, ok := s.callers(r)
	if !ok || user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return nil, false
	}
	if user.IsAdmin() {
		return user, true
	}
	// An environment owner qualifies: they already dispatch tests onto a
	// machine and read its results.
	envs, err := s.Store.OwnedEnvironmentCount(user.ID)
	if err != nil {
		log.Printf("performance analyze: environments of %s: %v", user.Username, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return nil, false
	}
	if envs == 0 {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "only an environment owner or an administrator can regenerate the site's performance analysis",
		})
		return nil, false
	}
	return user, true
}

// handleSummaries lists the generated analyses, newest first.
func (s *Service) handleSummaries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if s.Writer == nil {
		writeJSON(w, http.StatusOK, map[string]any{"summaries": []any{}})
		return
	}
	limit := 50
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be a whole number between 1 and 200"})
			return
		}
		limit = n
	}
	recs, err := s.Writer.ListPerformanceSummaries(limit)
	if err != nil {
		log.Printf("performance summaries: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	out := make([]summaryRefJSON, 0, len(recs))
	for i := range recs {
		out = append(out, toSummaryRefJSON(&recs[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"summaries": out})
}

// handleSummaryItem serves /api/performance/summaries/{id} (the file as JSON,
// which is what the page uploads back into the chart) and
// /api/performance/summaries/{id}/download (the same bytes as a file).
func (s *Service) handleSummaryItem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if s.Writer == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "this server cannot store performance summaries",
		})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/performance/summaries/")
	idStr, sub := rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		idStr, sub = rest[:i], rest[i+1:]
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid summary id"})
		return
	}
	if sub != "" && sub != "download" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	rec, err := s.Writer.GetPerformanceSummary(id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "summary not found"})
			return
		}
		log.Printf("performance summary %d: %v", id, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	content, err := s.Writer.PerformanceSummaryContent(r.Context(), rec)
	if err != nil {
		log.Printf("performance summary %d: read: %v", id, err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "the summary file could not be read"})
		return
	}
	if sub == "download" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", fmt.Sprintf(
			`attachment; filename="performance-summary-%s.json"`,
			rec.GeneratedAt.UTC().Format("20060102-150405")))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      rec.ID,
		"content": string(content),
	})
}

// summaryRefJSON is one generated analysis as the list and the analyze
// response show it: identity, what it covers, and the download path.
type summaryRefJSON struct {
	ID              int64     `json:"id"`
	GeneratedAt     time.Time `json:"generatedAt"`
	WindowDays      int       `json:"windowDays"`
	Since           time.Time `json:"since"`
	EnvironmentID   int64     `json:"environmentId,omitempty"`
	EnvironmentName string    `json:"environment,omitempty"`
	Cases           int       `json:"cases"`
	Points          int       `json:"points"`
	Size            int64     `json:"size"`
	CreatedBy       string    `json:"createdBy,omitempty"`
	DownloadPath    string    `json:"downloadPath"`
}

func toSummaryRefJSON(rec *store.PerformanceSummary) summaryRefJSON {
	return summaryRefJSON{
		ID:              rec.ID,
		GeneratedAt:     rec.GeneratedAt,
		WindowDays:      rec.WindowDays,
		Since:           rec.Since,
		EnvironmentID:   rec.EnvironmentID,
		EnvironmentName: rec.EnvironmentName,
		Cases:           rec.Cases,
		Points:          rec.Points,
		Size:            rec.Size,
		CreatedBy:       rec.CreatedBy,
		DownloadPath:    "/api/performance/summaries/" + strconv.FormatInt(rec.ID, 10) + "/download",
	}
}

// decodeJSON reads a JSON request body, refusing a body that is not an object.
func decodeJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}
