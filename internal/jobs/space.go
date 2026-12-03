package jobs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"cloudferry/internal/disk"
	"cloudferry/internal/store"
)

// spaceReservation is the exact MaxTransfer value one attempt may still write
// on a volume. The remaining part is computed from the attempt's live stats so
// bytes already written are not reserved twice.
type spaceReservation struct {
	group string
	limit uint64
}

// ErrNoSpace means the destination volume has no budget left for a transfer.
// It is a local condition, not an engine failure.
var ErrNoSpace = errors.New("нет свободного места в папке назначения")

// ErrDiskUnknown means the destination volume could not be measured. The
// launch fails closed: starting without a MaxTransfer could fill the disk.
var ErrDiskUnknown = errors.New("не удалось определить свободное место в папке назначения")

// reserveForLaunch measures the destination volume and reserves a share for
// job. The returned string is the rclone MaxTransfer value. The reservation is
// held until the attempt finishes or its stop is confirmed.
func (m *Manager) reserveForLaunch(job store.Job) (string, error) {
	m.spaceMu.Lock()
	defer m.spaceMu.Unlock()

	// Read reservations before free space. If stats advance between the two
	// reads, free space can only be lower than the value paired with the older
	// reservation; the opposite order can overestimate the available budget.
	device, err := m.deviceKey(job.Dest)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrDiskUnknown, err)
	}
	m.retryPendingLocked()
	if len(m.pendingSpace) > 0 {
		return "", fmt.Errorf("%w: unresolved active reservations", ErrDiskUnknown)
	}
	if len(m.blockedSpace[device]) > 0 {
		return "", ErrNoSpace
	}
	reserved := m.remainingOnLocked(device)
	free, _, err := m.diskUsage(job.Dest)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrDiskUnknown, err)
	}
	if free == 0 {
		return "", ErrNoSpace
	}
	totalBudget := disk.TransferLimit(free)
	if reserved >= totalBudget {
		return "", ErrNoSpace
	}
	budget := totalBudget - reserved
	want := budget
	if job.ExpectedBytes > 0 {
		expected := uint64(job.ExpectedBytes)
		if expected < want {
			want = expected
		}
	}
	limit, actual, ok := sizeLimit(want)
	if !ok || actual == 0 {
		return "", ErrNoSpace
	}
	if m.reservations == nil {
		m.reservations = map[string]map[string]spaceReservation{}
	}
	if m.reservations[device] == nil {
		m.reservations[device] = map[string]spaceReservation{}
	}
	m.reservations[device][job.ID] = spaceReservation{group: job.Group, limit: actual}
	if err := m.store.UpdateJob(job.ID, func(j *store.Job) bool {
		if j.Group != job.Group || (j.Status != store.StatusQueued && j.Status != store.StatusStopping) {
			return false
		}
		j.SpaceLimit = int64(actual)
		return true
	}); err != nil {
		delete(m.reservations[device], job.ID)
		if len(m.reservations[device]) == 0 {
			delete(m.reservations, device)
		}
		return "", fmt.Errorf("%w: save reservation: %v", ErrDiskUnknown, err)
	}
	return limit, nil
}

// releaseSpace frees the reservation of one attempt. The persisted SpaceLimit
// is cleared as well; the next attempt gets a new value from reserveForLaunch.
func (m *Manager) releaseSpace(id, group string) {
	m.spaceMu.Lock()
	defer m.spaceMu.Unlock()
	for device, jobs := range m.reservations {
		reservation, ok := jobs[id]
		if !ok || (group != "" && reservation.group != group) {
			continue
		}
		delete(jobs, id)
		if len(jobs) == 0 {
			delete(m.reservations, device)
		}
	}
	delete(m.pendingSpace, id)
	for device, jobs := range m.blockedSpace {
		delete(jobs, id)
		if len(jobs) == 0 {
			delete(m.blockedSpace, device)
		}
	}
	_ = m.store.UpdateJob(id, func(j *store.Job) bool {
		if group != "" && j.Group != group {
			return false
		}
		j.SpaceLimit = 0
		return true
	})
}

// releaseAllSpace drops reservations of every attempt of a job.
func (m *Manager) releaseAllSpace(id string) {
	m.releaseSpace(id, "")
}

// remainingOnLocked sums how much active attempts may still write on a volume.
func (m *Manager) remainingOnLocked(device string) uint64 {
	var total uint64
	for id, reservation := range m.reservations[device] {
		remaining := reservation.limit
		if job, ok := m.store.Job(id); ok && job.Stats.Bytes > 0 {
			written := uint64(job.Stats.Bytes)
			if written >= remaining {
				remaining = 0
			} else {
				remaining -= written
			}
		}
		if ^uint64(0)-total < remaining {
			return ^uint64(0)
		}
		total += remaining
	}
	return total
}

// retryPendingLocked retries active reservations whose volume was unavailable
// during startup. spaceMu must be held. If any remain, callers must fail closed.
func (m *Manager) retryPendingLocked() {
	for id, job := range m.pendingSpace {
		device, err := m.deviceKey(job.Dest)
		if err != nil {
			continue
		}
		if job.SpaceLimit <= 0 {
			if m.blockedSpace[device] == nil {
				m.blockedSpace[device] = map[string]struct{}{}
			}
			m.blockedSpace[device][id] = struct{}{}
			delete(m.pendingSpace, id)
			continue
		}
		if m.reservations == nil {
			m.reservations = map[string]map[string]spaceReservation{}
		}
		if m.reservations[device] == nil {
			m.reservations[device] = map[string]spaceReservation{}
		}
		m.reservations[device][id] = spaceReservation{group: job.Group, limit: uint64(job.SpaceLimit)}
		delete(m.pendingSpace, id)
	}
}

// retryPendingSpace is the background retry used by Poll; it does not require
// a new launch to make a recovered volume visible.
func (m *Manager) retryPendingSpace() {
	m.spaceMu.Lock()
	defer m.spaceMu.Unlock()
	m.retryPendingLocked()
}

// restoreReservations rebuilds the in-memory budget after a restart. The
// persisted SpaceLimit is the limit rclone is already using; restoring it must
// not clamp it to the current free space, because clamping would under-count
// what active jobs can still write. Unknown limits block the volume.
func (m *Manager) restoreReservations() {
	for _, job := range m.store.Jobs() {
		active := job.Status == store.StatusRunning || job.Status == store.StatusStopping
		if !active && !job.LaunchUncertain {
			continue
		}
		device, err := m.deviceKey(job.Dest)
		if err != nil {
			m.pendingSpace[job.ID] = job
			continue
		}
		if job.SpaceLimit <= 0 {
			if m.blockedSpace[device] == nil {
				m.blockedSpace[device] = map[string]struct{}{}
			}
			m.blockedSpace[device][job.ID] = struct{}{}
			continue
		}
		if m.reservations == nil {
			m.reservations = map[string]map[string]spaceReservation{}
		}
		if m.reservations[device] == nil {
			m.reservations[device] = map[string]spaceReservation{}
		}
		m.reservations[device][job.ID] = spaceReservation{group: job.Group, limit: uint64(job.SpaceLimit)}
	}
}

// sizeLimit formats an exact byte budget as an rclone SizeSuffix. It must not
// round down: MaxTransfer is a hard cutoff, so a rounded-down limit makes a
// transfer that fits the budget fail on its last file/byte.
func sizeLimit(bytes uint64) (string, uint64, bool) {
	if bytes == 0 {
		return "", 0, false
	}
	return fmt.Sprintf("%dB", bytes), bytes, true
}

// deviceKeyForPath names the filesystem volume that holds path. The nearest
// existing parent is used (rclone creates the destination itself), then the
// path is walked up while parent and child are the same file. The resulting
// mount directory is stable for every path on that volume, unlike the full
// destination path.
func deviceKeyForPath(path string) (string, error) {
	dir, err := nearestExistingDir(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return dir, nil
		}
		parentInfo, err := os.Stat(parent)
		if err != nil || !os.SameFile(info, parentInfo) {
			return dir, nil
		}
		dir, info = parent, parentInfo
	}
}

// nearestExistingDir walks up from path to the nearest directory that exists.
func nearestExistingDir(path string) (string, error) {
	dir := filepath.Clean(path)
	for {
		info, err := os.Stat(dir)
		if err == nil && info.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no existing parent directory for %s", path)
		}
		dir = parent
	}
}
