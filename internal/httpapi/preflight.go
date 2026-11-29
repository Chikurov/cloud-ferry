package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sort"
	"sync"
	"time"

	"cloudferry/internal/disk"
	"cloudferry/internal/jobs"
	"cloudferry/internal/store"
)

// preflightBudget is how long one shared volume count may run. The count is
// detached from the browser: a closed tab does not cancel it for the other
// tab that is waiting on the same selection.
const preflightBudget = 10 * time.Minute

type preflightResult struct {
	status int
	body   any
}

type preflightCall struct {
	done   chan struct{}
	result preflightResult
}

// preflightFlights lets a second request for the same selection wait on the
// count that is already running. refresh replaces that count with a new one;
// callers already waiting keep the result they joined.
type preflightFlights struct {
	mu      sync.Mutex
	current map[string]*preflightCall
}

func (p *preflightFlights) begin(key string, refresh bool) (*preflightCall, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == nil {
		p.current = map[string]*preflightCall{}
	}
	if !refresh {
		if call, ok := p.current[key]; ok {
			return call, false
		}
	}
	call := &preflightCall{done: make(chan struct{})}
	p.current[key] = call
	return call, true
}

func (p *preflightFlights) finish(key string, call *preflightCall) {
	p.mu.Lock()
	if p.current[key] == call {
		delete(p.current, key)
	}
	p.mu.Unlock()
	close(call.done)
}

func preflightSelectionKey(accountID string, src jobs.Source, dest string) string {
	paths := append([]string(nil), src.Paths...)
	files := append([]string(nil), src.Files...)
	excluded := append([]string(nil), src.Excluded...)
	sort.Strings(paths)
	sort.Strings(files)
	sort.Strings(excluded)
	raw, _ := json.Marshal([]any{accountID, src.Path, paths, files, excluded, dest})
	return string(raw)
}

func (s *Server) measurePreflight(account store.Account, src jobs.Source, dst string) preflightResult {
	ctx, cancel := context.WithTimeout(context.Background(), preflightBudget)
	defer cancel()

	fsPath, filter := jobs.SourceFS(account.Remote, src)
	sizeReq := map[string]any{"fs": fsPath}
	if filter != nil {
		sizeReq["_filter"] = filter
	}
	var size struct {
		Count int64 `json:"count"`
		Bytes int64 `json:"bytes"`
	}
	// Verify the selected folders first: a folder that no longer exists is a
	// user mistake, so it must answer 400 with the field to fix, exactly like
	// POST /api/jobs, instead of surfacing as an upstream 502. Individual files
	// are verified when the job starts; preflight sizes them, and statting up
	// to a hundred files would cost more than this UI step should.
	folders := jobs.Source{Path: src.Path, Paths: src.Paths}
	if err := jobs.VerifySources(ctx, s.cfg.Rclone, account.Remote, folders); err != nil {
		switch {
		case errors.Is(err, jobs.ErrSourceNotFound):
			return preflightResult{status: http.StatusBadRequest, body: sourceNotFoundPayload(sourceField(src), err)}
		case errors.Is(err, jobs.ErrSourceFileNotFound):
			return preflightResult{status: http.StatusBadRequest, body: sourceFileNotFoundPayload(err)}
		default:
			log.Printf("Не удалось проверить папки в облаке. Попробуйте ещё раз.: %v", err)
			return preflightResult{status: http.StatusBadGateway, body: map[string]string{
				"error": "Не удалось проверить папки в облаке. Попробуйте ещё раз.",
			}}
		}
	}
	if err := s.cfg.Rclone.Call(ctx, "operations/size", sizeReq, &size); err != nil {
		log.Printf("Не удалось посчитать объём. Попробуйте ещё раз.: %v", err)
		return preflightResult{status: http.StatusBadGateway, body: map[string]string{
			"error": "Не удалось посчитать объём. Попробуйте ещё раз.",
		}}
	}

	destNonEmpty := destinationMayContainFiles(dst)
	free, measureErr := disk.Free(dst)
	fits := true
	partialEstimate := false
	if measureErr == nil && size.Bytes > 0 && uint64(size.Bytes) > disk.TransferLimit(free) {
		// Existing files may be skipped by rclone. Only block a known empty
		// destination or a completely full filesystem.
		fits = free > 0 && destinationMayContainFiles(dst)
		partialEstimate = fits
	}
	return preflightResult{status: http.StatusOK, body: map[string]any{
		"files":           size.Count,
		"bytes":           size.Bytes,
		"free":            free,
		"freeKnown":       measureErr == nil,
		"partialEstimate": partialEstimate,
		"destNonEmpty":    destNonEmpty,
		"fits":            fits,
	}}
}
