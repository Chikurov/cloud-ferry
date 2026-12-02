package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"cloudferry/internal/rc"
	"cloudferry/internal/store"
)

// errCheckIncomplete distinguishes a completed rclone call that reported a
// failed walk from a transport failure. The former must become partial; the
// latter is retried while rclone is unavailable.
var errCheckIncomplete = errors.New("operations/check did not complete")

// claimVerify reserves the automatic destination check of one job.
func (m *Manager) claimVerify(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.verifying == nil {
		m.verifying = make(map[string]struct{})
	}
	if _, busy := m.verifying[id]; busy {
		return false
	}
	m.verifying[id] = struct{}{}
	return true
}

func (m *Manager) releaseVerify(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.verifying, id)
}

// startVerify launches the destination comparison for a job in the verifying
// state. The comparison does not block the poll loop: verification of a large
// tree can take a long time, and other running jobs must keep being polled.
// Poll and Recover call this again when the goroutine was lost.
func (m *Manager) startVerify(job store.Job) {
	if !m.claimVerify(job.ID) {
		return
	}
	go func() {
		defer m.releaseVerify(job.ID)
		// A manual check and the automatic one must not compare the same tree
		// concurrently. If the user's check owns the slot, Poll retries later.
		if !m.claimCheck(job.ID) {
			return
		}
		defer m.releaseCheck(job.ID)

		ctx, cancel := context.WithTimeout(context.Background(), m.opts.VerifyTimeout)
		defer cancel()
		result, err := m.checkDestination(ctx, job, false, false)
		m.completeVerify(job, result, err)
	}()
}

// completeVerify writes the terminal result of the automatic destination
// check. A successful transfer becomes done only when the destination has no
// missing, differing or error files; anything unproven becomes partial so the
// user can resume or run a manual check. A silent done is never written.
func (m *Manager) completeVerify(job store.Job, result store.CheckResult, checkErr error) {
	m.resetStatusError(job.ID)
	if checkErr != nil {
		log.Printf("jobs: verify %s: %v", job.ID, checkErr)
		// A not-yet-ready rclone is not proof that any file is missing. Keep
		// the job in verifying so Poll/Recover can run the comparison again
		// after the engine socket comes up.
		if rc.IsUnavailable(checkErr) &&
			!errors.Is(checkErr, errCheckIncomplete) &&
			!errors.Is(checkErr, context.DeadlineExceeded) &&
			!errors.Is(checkErr, context.Canceled) {
			return
		}
	}
	err := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
		if j.Status != store.StatusVerifying || j.Group != job.Group || j.RcloneJobID != job.RcloneJobID {
			return false
		}
		j.FinishedAt = time.Now().UTC()
		j.Error = ""
		j.ErrorTitle = ""
		j.ErrorAdvice = ""
		j.ErrorDetail = ""
		// Keep the counts for the UI: a differing file needs a different
		// action than a missing one, and the user must see why the task is
		// partial.
		j.AutoCheck = &result
		if checkErr != nil {
			j.Status = store.StatusPartial
			if errors.Is(checkErr, context.DeadlineExceeded) {
				j.ErrorTitle = "Проверка заняла слишком много времени"
				j.Error = j.ErrorTitle
				j.ErrorAdvice = "Проверьте список файлов или повторите проверку позже."
			} else {
				j.ErrorTitle = "Не удалось проверить, все ли файлы скачались"
				j.Error = j.ErrorTitle
				j.ErrorAdvice = "Проверьте связь с движком и повторите скачивание."
			}
			j.ErrorDetail = checkErr.Error()
			return true
		}
		if result.MissingOnDst+result.Differ+result.Broken > 0 {
			j.Status = store.StatusPartial
			j.ErrorTitle = "Скачались не все файлы"
			j.Error = j.ErrorTitle
			j.ErrorAdvice = "Повторите: недостающие файлы будут скачаны, существующие — не перезаписаны. Если файл отличается, выберите другую папку."
			j.ErrorDetail = fmt.Sprintf("missingOnDst=%d differ=%d error=%d",
				result.MissingOnDst, result.Differ, result.Broken)
			return true
		}
		if result.HashType == "none" {
			// Some WebDAV remotes expose no content hash. Size is all that can
			// be compared; keep the job usable but make the limitation visible.
			j.Status = store.StatusDone
			j.Warning = "Проверено только по размеру: облако не предоставляет хеши. Содержимое файлов не сверялось."
			j.Error = ""
			j.ErrorTitle = ""
			j.ErrorAdvice = ""
			j.ErrorDetail = ""
			j.FinishedAt = time.Now().UTC()
			return true
		}
		j.Status = store.StatusDone
		j.Warning = ""
		return true
	})
	if err != nil {
		log.Printf("jobs: save verification for %s: %v", job.ID, err)
	}
}

// checkDestination runs operations/check between the job source and its
// destination. wantMatch asks for the (potentially huge) match list; the
// automatic verification does not need it and only counts differences. The
// one-way mode ignores files that exist only in the destination, so a
// non-empty download folder is not reported as a difference.
func (m *Manager) checkDestination(ctx context.Context, job store.Job, wantMatch, sizeOnly bool) (store.CheckResult, error) {
	req := map[string]any{
		"dstFs":        job.Dest,
		"oneWay":       true,
		"missingOnDst": true,
		"differ":       true,
		"error":        true,
	}
	if sizeOnly {
		// Size is enough to tell a complete download from a partial one and is
		// much cheaper than hashing both sides. If an older rclone ignores the
		// option it simply compares hashes too; the result is stricter.
		req["_config"] = map[string]any{"SizeOnly": true}
	}
	srcFs, filter := SourceFS(remoteOf(job.Source), sourceForJob(job))
	req["srcFs"] = srcFs
	if filter != nil {
		req["_filter"] = filter
	}

	var out struct {
		HashType     string   `json:"hashType"`
		Match        []string `json:"match"`
		MissingOnDst []string `json:"missingOnDst"`
		Differ       []string `json:"differ"`
		Error        []string `json:"error"`
		Success      *bool    `json:"success"`
		Status       string   `json:"status"`
	}
	hashType := ""
	matched, differ, missingOnDst, broken := 0, 0, 0, 0
	success := (*bool)(nil)
	status := ""
	if streamer, ok := m.rc.(streamCaller); ok {
		if wantMatch {
			// The match list can exceed rc's 32 MiB response limit, so it is
			// counted while rclone streams it and never buffered.
			req["match"] = true
		}
		err := streamer.StreamCall(ctx, "operations/check", req, func(key string, dec *json.Decoder) error {
			switch key {
			case "hashType":
				return dec.Decode(&hashType)
			case "success":
				return dec.Decode(&success)
			case "status":
				return dec.Decode(&status)
			case "match", "differ", "missingOnDst", "error":
				n, err := countJSONStrings(dec)
				if err != nil {
					return err
				}
				switch key {
				case "match":
					matched = n
				case "differ":
					differ = n
				case "missingOnDst":
					missingOnDst = n
				case "error":
					broken = n
				}
				return nil
			default:
				return skipJSONValue(dec)
			}
		})
		if err != nil {
			return store.CheckResult{}, err
		}
	} else {
		if err := m.rc.Call(ctx, "operations/check", req, &out); err != nil {
			return store.CheckResult{}, err
		}
		hashType = out.HashType
		matched = len(out.Match)
		differ = len(out.Differ)
		missingOnDst = len(out.MissingOnDst)
		broken = len(out.Error)
		success = out.Success
		status = out.Status
	}

	// rclone answers operations/check with HTTP 200 even when the walk itself
	// failed. It also uses success=false for an ordinary "N differences found"
	// result, so only an unsuccessful answer with no reported differences is
	// an unverified check. With differences present, the counts below decide
	// between done and partial.
	if success != nil && !*success && differ+missingOnDst+broken == 0 {
		if status == "" {
			status = "operations/check did not complete"
		}
		return store.CheckResult{}, fmt.Errorf("%w: %s", errCheckIncomplete, status)
	}
	if hashType == "" {
		hashType = "size"
	}
	return store.CheckResult{
		HashType:     hashType,
		Matched:      matched,
		Differ:       differ,
		MissingOnDst: missingOnDst,
		Broken:       broken,
		CheckedAt:    time.Now().UTC(),
	}, nil
}
