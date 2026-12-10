package indexer

import (
	"context"
	"path"
	"slices"
	"strings"
)

type SearchRequest struct {
	Key   Key
	Path  string
	Query string
	Limit int
}

type Hit struct {
	Path  string `json:"path"`
	Entry Entry  `json:"entry"`
}

type SearchPage struct {
	Hits      []Hit    `json:"hits"`
	Coverage  Coverage `json:"coverage"` // Partial: a zero result does not mean "not found"
	Truncated bool     `json:"truncated"`
}

// Search matches names case-insensitively within indexed directories under Path.
func (ix *Indexer) Search(ctx context.Context, req SearchRequest) (SearchPage, error) {
	root := cleanPath(req.Path)
	limit := ix.clampLimit(req.Limit)
	q := strings.ToLower(req.Query)
	ix.mu.Lock()
	defer ix.mu.Unlock()
	pvc, err := ix.lookup(req.Key)
	if err != nil {
		return SearchPage{}, err
	}
	sp := SearchPage{Hits: []Hit{}, Coverage: CoverageUnindexed}
	if pvc.dirs[root] == nil {
		return sp, nil
	}
	sp.Coverage = CoverageComplete
	var dirs []string
	for p := range pvc.dirs {
		if under(p, root) {
			dirs = append(dirs, p)
		}
	}
	slices.Sort(dirs)
	n := 0
	for _, dp := range dirs {
		d := pvc.dirs[dp]
		if d.coverage != CoverageComplete {
			sp.Coverage = CoveragePartial
		}
		for _, e := range d.entries {
			if n++; n%4096 == 0 && ctx.Err() != nil {
				return SearchPage{}, ctx.Err()
			}
			if e.Type == TypeDir && pvc.dirs[path.Join(dp, e.Name)] == nil {
				sp.Coverage = CoveragePartial
			}
			if sp.Truncated || !strings.Contains(strings.ToLower(e.Name), q) {
				continue
			}
			if len(sp.Hits) == limit {
				sp.Truncated = true
				continue
			}
			sp.Hits = append(sp.Hits, Hit{Path: path.Join(dp, e.Name), Entry: e})
		}
	}
	return sp, nil
}
