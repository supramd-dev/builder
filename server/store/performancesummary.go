package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Performance summary files: the output of "analyze the whole history", one
// file per analysis, holding every case's metrics, environments and full point
// series.
//
// The bytes live in object storage like an artifact's, but under their own key
// namespace — deliberately NOT under "runs/", because SweepOrphanObjects
// reclaims everything under that prefix the database does not reference, and a
// summary is referenced by its own row, not by a run.
//
// The row is metadata only: what the file covers (window, environment), when
// it was generated, and how much is in it. Listing summaries never reads the
// files.

// PerformanceSummary is one generated analysis.
type PerformanceSummary struct {
	ID int64 `gorm:"primaryKey"`
	// ObjectKey / Size are the file's reference, exactly as an artifact's are:
	// the bytes are in object storage, the row says where and how big.
	ObjectKey string `gorm:"not null;default:''"`
	Size      int64  `gorm:"not null;default:0"`
	// WindowDays and Since describe what was analyzed. EnvironmentID 0 means
	// every machine.
	WindowDays      int       `gorm:"not null;default:0"`
	Since           time.Time `gorm:"not null"`
	EnvironmentID   int64     `gorm:"index;not null;default:0"`
	EnvironmentName string    `gorm:"not null;default:''"`
	// Cases and Points say how much the file holds, for the list: how many
	// benchmark cases it covers and how many measurements it was built from.
	Cases  int `gorm:"not null;default:0"`
	Points int `gorm:"not null;default:0"`
	// GeneratedAt is when the analysis ran; CreatedBy names the account that
	// asked for it.
	GeneratedAt time.Time `gorm:"not null"`
	CreatedBy   string    `gorm:"not null;default:''"`
	CreatedAt   time.Time `gorm:"not null;default:CURRENT_TIMESTAMP"`
}

// summaryKeyNamespace is the object-key directory summaries live under, next
// to (never under) the runs prefix.
const summaryKeyNamespace = "performance-summaries"

// PerformanceSummaryKey builds the object key of one summary file:
// "<prefix>/performance-summaries/<unix-nano>.json". The name is the
// generation time, so a listing sorts chronologically and two analyses of the
// same window never collide.
func PerformanceSummaryKey(keyPrefix string, generatedAt time.Time) string {
	name := fmt.Sprintf("%d.json", generatedAt.UTC().UnixNano())
	if p := strings.Trim(keyPrefix, "/"); p != "" {
		return p + "/" + summaryKeyNamespace + "/" + name
	}
	return summaryKeyNamespace + "/" + name
}

// CreatePerformanceSummary uploads one summary file and records its metadata.
// The upload happens before the insert: a row pointing at an object that does
// not exist would list a summary nobody can download, while an object without
// a row is invisible and harmless.
func (s *Store) CreatePerformanceSummary(rec *PerformanceSummary, content []byte) error {
	objs, err := s.requireObjects()
	if err != nil {
		return err
	}
	ctx, cancel := objectCtx()
	defer cancel()

	key := PerformanceSummaryKey(objs.KeyPrefix(), rec.GeneratedAt)
	meta, err := objs.Put(ctx, key, content)
	if err != nil {
		return fmt.Errorf("store: upload performance summary: %w", err)
	}
	rec.ObjectKey = key
	rec.Size = meta.Size
	if rec.Size == 0 {
		rec.Size = int64(len(content))
	}
	if err := s.DB.Create(rec).Error; err != nil {
		// Best effort: drop the object the row would have pointed at.
		_ = objs.Delete(ctx, key)
		return fmt.Errorf("store: record performance summary: %w", err)
	}
	return nil
}

// ListPerformanceSummaries returns the generated analyses, newest first.
func (s *Store) ListPerformanceSummaries(limit int) ([]PerformanceSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []PerformanceSummary
	err := s.DB.Order("generated_at DESC, id DESC").Limit(limit).Find(&out).Error
	return out, err
}

// GetPerformanceSummary loads one analysis' metadata.
func (s *Store) GetPerformanceSummary(id int64) (*PerformanceSummary, error) {
	var rec PerformanceSummary
	if err := s.DB.First(&rec, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &rec, nil
}

// PerformanceSummaryContent returns one analysis file's bytes.
func (s *Store) PerformanceSummaryContent(ctx context.Context, rec *PerformanceSummary) ([]byte, error) {
	objs, err := s.requireObjects()
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.ObjectKey == "" {
		return nil, ErrNotFound
	}
	return objs.Get(ctx, rec.ObjectKey)
}

// DeletePerformanceSummaries removes every stored analysis: the metadata rows
// and their objects. It returns how many rows went.
//
// The objects go first. A failure there leaves the rows, so the caller reports
// an error and nothing has been lost — whereas deleting the rows first would
// orphan objects nothing can name again (the summary keys are not under the
// runs prefix, so the artifact sweep does not reclaim them).
func (s *Store) DeletePerformanceSummaries() (int, error) {
	var recs []PerformanceSummary
	if err := s.DB.Find(&recs).Error; err != nil {
		return 0, err
	}
	if len(recs) == 0 {
		return 0, nil
	}
	if objs, err := s.requireObjects(); err == nil {
		ctx, cancel := objectCtx()
		defer cancel()
		for i := range recs {
			if recs[i].ObjectKey == "" {
				continue
			}
			if err := objs.Delete(ctx, recs[i].ObjectKey); err != nil {
				return 0, fmt.Errorf("store: delete performance summary object: %w", err)
			}
		}
	}
	res := s.DB.Where("id IN ?", summaryIDs(recs)).Delete(&PerformanceSummary{})
	if res.Error != nil {
		return 0, res.Error
	}
	return int(res.RowsAffected), nil
}

// summaryIDs lists the records' ids, for one DELETE ... IN.
func summaryIDs(recs []PerformanceSummary) []int64 {
	ids := make([]int64, len(recs))
	for i := range recs {
		ids[i] = recs[i].ID
	}
	return ids
}

// OwnedEnvironmentCount is how many environments an account owns. It is the
// narrow read the performance module's analyze permission needs — "is this
// caller trusted to run tests on the site?" — without holding a *Store or
// knowing what an environment is otherwise.
func (s *Store) OwnedEnvironmentCount(ownerID int64) (int64, error) {
	var n int64
	err := s.DB.Model(&TestEnvironment{}).Where("owner_id = ?", ownerID).Count(&n).Error
	return n, err
}
