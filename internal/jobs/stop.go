package jobs

import (
	"context"
	"log"
	"time"

	"cloudferry/internal/store"
)

// jobList is the subset of rclone's job/list answer the manager needs.
// ExecuteID names the running rclone instance: numeric job ids restart from 1
// after an engine restart, so the pair (executeId, jobid) is what identifies a
// job, not the id alone.
type jobList struct {
	ExecuteID   string  `json:"executeId"`
	JobIDs      []int64 `json:"jobids"`
	RunningIDs  []int64 `json:"runningIds"`
	FinishedIDs []int64 `json:"finishedIds"`
}

// listJobs asks the engine which job ids exist right now.
func (m *Manager) listJobs(ctx context.Context) (jobList, error) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var out jobList
	if err := m.rc.Call(callCtx, "job/list", nil, &out); err != nil {
		return jobList{}, err
	}
	return out, nil
}

// statusOfID reads one engine job by id. job/status reports a finished-but-
// failed transfer with success=false and a top-level "error" string; that is
// payload, not a failed rc call.
func (m *Manager) statusOfID(ctx context.Context, jobID int64) (rcloneStatus, error) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var status rcloneStatus
	caller, ok := m.rc.(payloadErrorCaller)
	if !ok {
		err := m.rc.Call(callCtx, "job/status", map[string]any{"jobid": jobID}, &status)
		return status, err
	}
	err := caller.CallWithPayloadError(callCtx, "job/status", map[string]any{"jobid": jobID}, &status)
	return status, err
}

// findAttempt finds every engine job belonging to the attempt recorded on
// job. A numeric id is only a lookup key; group/executeId establish identity.
// It scans the whole group because one transfer attempt can own more than one
// rclone job (for example after a lost launch): a finished recorded job does
// not prove that a sibling job has stopped.
func (m *Manager) findAttempt(ctx context.Context, job store.Job) (rcloneStatus, bool, error) {
	var recorded *rcloneStatus
	if job.RcloneJobID != 0 {
		status, err := m.statusOfID(ctx, job.RcloneJobID)
		switch {
		case err == nil:
			if sameTransfer(job, status) {
				copy := status
				recorded = &copy
			}
		case isMissingJob(err):
			// The recorded job is gone; the group may still own another job.
		default:
			return rcloneStatus{}, false, err
		}
	}

	list, err := m.listJobs(ctx)
	if err != nil {
		return rcloneStatus{}, false, err
	}
	// A different executeId proves rclone restarted: no job from the recorded
	// attempt can survive, and the stored numeric id may now be foreign.
	if job.ExecuteID != "" && list.ExecuteID != "" && job.ExecuteID != list.ExecuteID {
		return rcloneStatus{}, false, nil
	}
	var finished *rcloneStatus
	for _, id := range orderedJobs(list, job.RcloneJobID) {
		status, err := m.statusOfID(ctx, id)
		if err != nil {
			if isMissingJob(err) {
				continue
			}
			return rcloneStatus{}, false, err
		}
		if !sameTransfer(job, status) {
			continue
		}
		if !status.Finished {
			return status, true, nil
		}
		if finished == nil {
			copy := status
			finished = &copy
		}
	}
	if recorded != nil {
		if !recorded.Finished {
			return *recorded, true, nil
		}
		return *recorded, true, nil
	}
	if finished != nil {
		return *finished, true, nil
	}
	return rcloneStatus{}, false, nil
}

// probeAttemptStopped returns whether the group has no live job. It reports
// the recorded job result as a fallback so a successful transfer can still be
// finalised; a finished sibling is not enough to release the destination.
func (m *Manager) probeAttemptStopped(ctx context.Context, job store.Job) (bool, rcloneStatus, error) {
	status, found, err := m.findAttempt(ctx, job)
	if err != nil {
		return false, rcloneStatus{}, err
	}
	if found && !status.Finished {
		return false, status, nil
	}
	return !found || status.Finished, status, nil
}

// orderedJobs lists job ids running first, then finished, then anything else.
// IDs are not trusted as identity, only as lookup keys, so a reused id cannot
// make a foreign job look like this attempt.
func orderedJobs(list jobList, skip int64) []int64 {
	seen := make(map[int64]struct{}, len(list.JobIDs)+len(list.RunningIDs)+len(list.FinishedIDs))
	out := make([]int64, 0, len(seen))
	add := func(ids []int64) {
		for _, id := range ids {
			if id == 0 || id == skip {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	add(list.RunningIDs)
	add(list.FinishedIDs)
	add(list.JobIDs)
	return out
}

// markCanceled finishes a stopping attempt after the engine confirmed that it
// is gone, or after the user's stop made it finish with an error. A transfer
// that finished successfully is handled by finalize instead.
func (m *Manager) markCanceled(job store.Job, detail string) {
	m.resetStatusError(job.ID)
	updated := false
	if err := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
		if j.Group != job.Group || j.RcloneJobID != job.RcloneJobID || j.Status != store.StatusStopping {
			return false
		}
		j.Status = store.StatusCanceled
		// A canceled stop was confirmed by the engine: the attempt group is
		// gone, so no launch uncertainty is left behind.
		j.LaunchUncertain = false
		j.Error = ""
		j.ErrorTitle = ""
		j.ErrorAdvice = ""
		j.ErrorDetail = detail
		j.FinishedAt = time.Now().UTC()
		updated = true
		return true
	}); err != nil {
		log.Printf("jobs: mark %s canceled: %v", job.ID, err)
		return
	}
	if !updated {
		return
	}
	m.releaseSpace(job.ID, job.Group)
}

// pollStopping drives one stopping job towards its terminal state. The attempt
// group is stopped again on every pass: a launch whose answer was lost may
// have reached rclone after the first stop request. The record stays stopping
// while the engine is unreachable or the job still runs; only confirmed absence
// (or a finished result) settles it.
func (m *Manager) pollStopping(ctx context.Context, job store.Job) bool {
	// A sync/copy call may still be in flight. Do not read or confirm an
	// uncertain anchor yet: the request may not have reached any instance.
	if m.isLaunching(job.ID) {
		return true
	}
	if job.LaunchUncertain {
		m.ensureLaunchAnchor(ctx, job)
		settled, err := m.confirmLaunchUncertain(ctx, job)
		if err != nil || !settled {
			return false
		}
		status, found, err := m.findAttempt(ctx, job)
		if err != nil {
			return false
		}
		if found && status.Finished {
			if status.Success {
				m.finalize(job, status)
			} else {
				m.markCanceled(job, status.Error)
			}
			return true
		}
		if !found {
			m.markCanceled(job, "")
			return true
		}
		return true
	}
	if job.Group != "" {
		if err := m.stopGroup(ctx, job.Group); err != nil {
			log.Printf("jobs: poll %s: cannot confirm the stop: %v", job.ID, err)
			return false
		}
	}
	if m.isLaunching(job.ID) {
		// The launch owner stops the fresh engine job when markRunning loses
		// the record; until then the attempt must stay stopping.
		return true
	}
	status, found, err := m.findAttempt(ctx, job)
	if err != nil {
		log.Printf("jobs: poll %s: cannot confirm the transfer is gone: %v", job.ID, err)
		return false
	}
	if !found {
		m.markCanceled(job, "")
		return true
	}
	if !status.Finished {
		return true
	}
	if status.Success {
		m.finalize(job, status)
		return true
	}
	m.markCanceled(job, status.Error)
	return true
}
