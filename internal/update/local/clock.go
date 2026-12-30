package local

import (
	"time"

	"github.com/shaul/mesh/internal/worker"
	"golang.org/x/sys/unix"
)

// awakeNow reads the clock that stops while the machine sleeps and that nobody
// can set. All processes of one boot share it, so a replaced watcher continues
// the budget of the one before. Its readings look like dates shortly after 1970
// and only compare with each other.
func awakeNow() time.Time {
	var reading unix.Timespec
	_ = unix.ClockGettime(awakeClock, &reading) // every supported kernel has this clock
	return time.Unix(reading.Unix()).UTC()
}

// allow gives the current phase a fresh budget of waking time.
func (r *trialRecord) allow(budget time.Duration) {
	r.Boot, r.Deadline, r.Healthy = worker.BootID(), awakeNow().Add(budget), healthy{}
}

func (r trialRecord) remaining() time.Duration { return r.Deadline.Sub(awakeNow()) }

func (r trialRecord) expired() bool { return r.remaining() <= 0 }

// allowAfterReboot replaces a deadline whose clock ended with an earlier boot.
func (r *trialRecord) allowAfterReboot(timing trialTiming) {
	if r.Boot == worker.BootID() {
		return
	}
	if r.Phase == rollingBack {
		r.allow(timing.restore)
		return
	}
	r.allow(timing.deadline)
}
