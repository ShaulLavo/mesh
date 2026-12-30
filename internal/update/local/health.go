package local

import (
	"log"
	"net"
	"path/filepath"
	"time"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/sockdiag"
)

func checkTrialHealth(state string, r trialRecord, timing trialTiming) string {
	var ready int
	for {
		pid, ok := sampleHealth(state, r.To.Digest)
		if ready != 0 && pid != 0 && pid != ready {
			return "daemon_restarted"
		}
		// Only an unhealthy sample refuses the version. A daemon that is
		// healthy at the deadline gets to finish its soak.
		if !ok && r.expired() {
			return "readiness_timeout"
		}
		if ok {
			ready = pid
		}
		r.recordHealth(state, pid, ok)
		if ok && awakeNow().Sub(r.Healthy.Since) >= timing.soak {
			return ""
		}
		time.Sleep(timing.sample)
	}
}

// recordHealth writes the record only when a healthy period begins or ends.
func (r *trialRecord) recordHealth(state string, pid int, ok bool) {
	current := healthy{}
	if ok {
		current = healthy{PID: pid, Since: awakeNow()}
	}
	if current.PID == r.Healthy.PID {
		return
	}
	r.Healthy = current
	if err := writeTrial(state, *r); err != nil {
		log.Printf("Mesh update trial could not save the daemon's health: %v", err)
	}
}

func readyPID(state, digest string) int {
	pid, ready := sampleHealth(state, digest)
	if !ready {
		return 0
	}
	return pid
}

func sampleHealth(state, digest string) (int, bool) {
	address := &net.UnixAddr{Name: filepath.Join(state, "daemon.sock"), Net: "unix"}
	connection, err := net.DialTimeout("unix", address.Name, time.Second)
	if err != nil {
		return 0, false
	}
	defer connection.Close() //nolint:errcheck // probe only
	pid, peerErr := sockdiag.UnixPeerPID(connection)
	if peerErr != nil || pid <= 0 || connection.SetDeadline(time.Now().Add(time.Second)) != nil {
		return 0, false
	}
	request, err := (protocol.Control{Type: protocol.TypeHostInfo, RequestID: protocol.UpdateHealthRequestID}).Encode()
	if err != nil || protocol.NewWriter(connection).WriteControl(request) != nil {
		return pid, false
	}
	frame, err := protocol.NewReader(connection).ReadFrame()
	if err != nil || frame.Kind != protocol.KindControl {
		return pid, false
	}
	reply, err := protocol.DecodeControl(frame.Payload)
	if err != nil || reply.Type != protocol.TypeHostInfoResult || reply.Host == nil || reply.Host.Build == nil {
		return pid, false
	}
	return pid, reply.Host.Build.Digest == digest && reply.Host.Ready != nil && *reply.Host.Ready
}
