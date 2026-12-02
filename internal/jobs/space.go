package jobs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"cloudferry/internal/disk"
	"cloudferry/internal/store"
)

// spaceReservation is how many bytes one attempt may still write on a volume.
// The amount is the rclone MaxTransfer value, so it is an upper bound rather
// than a guess: a second job on the same volume sees the remainder only.
type spaceReservation struct {
	group string
	bytes uint64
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
//
// The budget is the free space minus reservations of other attempts on the
// same volume, with the usual ten-percent safety margin. ExpectedBytes, when
// known from preflight, caps the share so one job does not reserve a whole
// disk for a small transfer. An unknown expected size reserves the budget.
func (m *Manager) reserveForLaunch(job store.Job) (string, error) {
	m.spaceMu.Lock()
	defer m.spaceMu.Unlock()

	free, _, err := m.diskUsage(job.Dest)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrDiskUnknown, err)
	}
	if free == 0 {
		return "", ErrNoSpace
	}
	device, err := m.deviceKey(job.Dest)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrDiskUnknown, err)
	}
	// The ten-percent safety margin belongs to the whole volume, not to each
	// job separately. Compute the volume budget first, then subtract reservations.
	totalBudget := disk.TransferLimit(free)
	reserved := m.reservedOnLocked(device)
	if reserved >= totalBudget {
		return "", ErrNoSpace
	}
	budget := totalBudget - reserved
	if budget == 0 {
		return "", ErrNoSpace
	}
	want := budget
	if job.ExpectedBytes > 0 {
		expected := uint64(job.ExpectedBytes)
		// ExpectedBytes is the whole source, not the remaining bytes: a
		// non-empty destination or a resumed partial download can need much
		// less. Cap the share at the expected size when it fits, but do not
		// reject a job just because the source total exceeds the current
		// budget; the engine will stop at the exact MaxTransfer.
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
	m.reservations[device][job.ID] = spaceReservation{group: job.Group, bytes: actual}
	return limit, nil
}

// releaseSpace frees the reservation of one attempt. An empty group releases
// every reservation of the job, which is what Resume needs when the previous
// attempt is abandoned. It is safe to call more than once.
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
}

// releaseAllSpace drops reservations of every attempt of a job.
func (m *Manager) releaseAllSpace(id string) {
	m.releaseSpace(id, "")
}

// reservedOnLocked sums reservations for a volume; spaceMu must be held.
func (m *Manager) reservedOnLocked(device string) uint64 {
	var total uint64
	for _, reservation := range m.reservations[device] {
		if ^uint64(0)-total < reservation.bytes {
			return ^uint64(0)
		}
		total += reservation.bytes
	}
	return total
}

// restoreReservations rebuilds the in-memory budget after a restart. Running
// and stopping attempts are already writing, so their remaining expected bytes
// are reserved again; the result is best effort because the disk may have
// changed while the app was down. Unknown-size attempts are left unreserved.
func (m *Manager) restoreReservations() {
	for _, job := range m.store.Jobs() {
		active := job.Status == store.StatusRunning || job.Status == store.StatusStopping
		if !active && !job.LaunchUncertain {
			continue
		}
		var remaining uint64
		if job.ExpectedBytes > 0 {
			remaining = uint64(job.ExpectedBytes)
			if job.Stats.Bytes > 0 && job.Stats.Bytes < int64(remaining) {
				remaining -= uint64(job.Stats.Bytes)
			}
		} else {
			// Unknown size: reserve the whole remaining volume budget. This is
			// deliberately conservative; a launch that may still be writing
			// must not let another job claim the same bytes.
			free, _, err := m.diskUsage(job.Dest)
			if err != nil {
				continue
			}
			remaining = free
		}
		if err := m.reserveKnown(job, remaining); err != nil {
			continue
		}
	}
}

// reserveKnown reserves bytes on the job's volume without measuring the
// expected size again. It is used to re-establish reservations at startup.
func (m *Manager) reserveKnown(job store.Job, bytes uint64) error {
	m.spaceMu.Lock()
	defer m.spaceMu.Unlock()
	device, err := m.deviceKey(job.Dest)
	if err != nil {
		return err
	}
	free, _, err := m.diskUsage(job.Dest)
	if err != nil {
		return err
	}
	totalBudget := disk.TransferLimit(free)
	reserved := m.reservedOnLocked(device)
	if reserved >= totalBudget {
		return nil
	}
	available := totalBudget - reserved
	if bytes > available {
		bytes = available
	}
	if bytes == 0 {
		return nil
	}
	if m.reservations == nil {
		m.reservations = map[string]map[string]spaceReservation{}
	}
	if m.reservations[device] == nil {
		m.reservations[device] = map[string]spaceReservation{}
	}
	m.reservations[device][job.ID] = spaceReservation{group: job.Group, bytes: bytes}
	return nil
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
