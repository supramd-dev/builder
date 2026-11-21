package performance

import (
	"context"
	"net/http"

	"md-builder/server/store"
)

// AuthWrapper wraps a handler so that only a signed-in user reaches it. The
// host hands over its own — *api.Server's AuthMiddleware method is one — which
// is how this package gets authentication without importing the API package:
// the two stay independent, and the module can be tested with a stub.
type AuthWrapper func(next http.HandlerFunc) http.HandlerFunc

// CallerLookup reports the signed-in account behind a request. The host hands
// one over for the same reason it hands over the auth wrapper: the analyze
// route has to decide a permission (may this account replace the site's
// analysis?), and that decision lives with the host's accounts, not here.
//
// *api.Server.CallerFrom is one. A nil lookup means the host did not wire
// permissions: the read routes work, the analyze route refuses.
type CallerLookup func(r *http.Request) (*store.User, bool)

// Writer is what the module needs to keep an analysis: upload its file and
// record the metadata. *store.Store implements it. Splitting it from Loader
// keeps the read path (which the history page needs) free of the write path
// (which only an analyze request needs), and lets the module's tests hand in
// a recording double for one without the other.
type Writer interface {
	// CreatePerformanceSummary uploads one summary file and records its row.
	CreatePerformanceSummary(rec *store.PerformanceSummary, content []byte) error
	// DeletePerformanceSummaries removes every stored analysis, returning how
	// many rows went with it. An analysis replaces its predecessors (see
	// handleAnalyze), so this is the first half of the replace.
	DeletePerformanceSummaries() (int, error)
	// ListPerformanceSummaries returns the analyses, newest first.
	ListPerformanceSummaries(limit int) ([]store.PerformanceSummary, error)
	// GetPerformanceSummary loads one analysis' metadata.
	GetPerformanceSummary(id int64) (*store.PerformanceSummary, error)
	// PerformanceSummaryContent returns one analysis file's bytes.
	PerformanceSummaryContent(ctx context.Context, rec *store.PerformanceSummary) ([]byte, error)
}

// Service is the module. A host server builds one and registers it; nothing
// else in the codebase needs to know it exists.
type Service struct {
	// Store is where the data comes from: *store.Store in production, a fake
	// in the module's own tests.
	Store Loader
	// Writer keeps the analysis files. Nil means the module can read history
	// but not analyze it: the analyze routes answer 503 and the list is empty.
	Writer Writer

	// callers is the host's account lookup, set by Register: the analyze route
	// uses it to decide who may replace the site-wide analysis.
	callers CallerLookup
}

// New returns the module backed by the given loader and writer. A nil writer
// is allowed — a host may want the history page without the analysis.
func New(l Loader, w Writer) *Service { return &Service{Store: l, Writer: w} }

// Register mounts the module's routes on mux. auth is the host's "signed-in
// users only" wrapper; it is required — a nil one is a programming error at
// startup rather than a route that quietly serves every caller. callers may be
// nil, which leaves the analyze route refusing (it cannot decide a permission
// without an identity).
func (s *Service) Register(mux *http.ServeMux, auth AuthWrapper, callers CallerLookup) {
	if auth == nil {
		panic("performance: Register needs the host's auth wrapper")
	}
	s.callers = callers
	mux.HandleFunc("/api/performance", auth(s.handleHistory))
	mux.HandleFunc("/api/performance/analyze", auth(s.handleAnalyze))
	mux.HandleFunc("/api/performance/summaries", auth(s.handleSummaries))
	mux.HandleFunc("/api/performance/summaries/", auth(s.handleSummaryItem))
}
