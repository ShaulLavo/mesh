package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	meshserve "github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/sockdiag"
	"github.com/shaul/mesh/internal/worker"
)

const (
	demandPollInterval     = 100 * time.Millisecond
	demandProbeTimeout     = 250 * time.Millisecond
	demandOutputTimeout    = 5 * time.Second
	demandFailureLines     = 20
	demandFailureLineBytes = 240
)

func dialUpstream(ctx context.Context, address string) error {
	ctx, cancel := context.WithTimeout(ctx, demandProbeTimeout)
	defer cancel()
	var dialer net.Dialer
	connection, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	return connection.Close()
}

// awaitReady waits until every upstream of service accepts (with positive socket
// attribution on managed proxy routes), the session ends, or the ready timeout passes.
func (m *demandManager) awaitReady(ctx context.Context, service meshserve.Service, id string) error {
	deadline := time.Now().Add(service.Demand.ReadyTimeout)
	ports := service.UpstreamPorts()
	numPorts := parseNumericPorts(ports)
	attr, hasAttr := m.sessions.(attributedDemandSessions)
	requireAttribution := hasAttr && service.Kind == meshserve.Proxy && len(numPorts) > 0 && m.verifyListeners != nil
	for {
		if code, ended := m.sessions.sessionExit(id); ended {
			return m.startFailure(ctx, service, id, exitDescription(code), false)
		}
		ready, fatal := m.probeReadyOnce(ctx, service, id, ports, numPorts, attr, requireAttribution)
		if fatal != nil {
			return m.startFailure(ctx, service, id, fatal.Error(), true)
		}
		if ready {
			return nil
		}
		if !time.Now().Before(deadline) {
			reason := fmt.Sprintf("%s did not accept within %s", portList(ports), service.Demand.ReadyTimeout)
			return m.startFailure(ctx, service, id, reason, true)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("route %s: %w", service.Route(), ctx.Err())
		case <-time.After(m.poll):
		}
	}
}

func (m *demandManager) probeReadyOnce(
	ctx context.Context,
	service meshserve.Service,
	id string,
	ports []string,
	numPorts []uint16,
	attr attributedDemandSessions,
	requireAttribution bool,
) (bool, error) {
	if !requireAttribution {
		return m.allAccept(ctx, ports), nil
	}
	verified, ok, fatal := m.checkAttributedListeners(ctx, attr, id, numPorts)
	if fatal != nil {
		return false, fatal
	}
	if !ok || !m.allAcceptVerified(ctx, ports, verified) {
		return false, nil
	}
	m.recordVerifiedListeners(service.Name, id, verified)
	return true, nil
}

func (m *demandManager) checkAttributedListeners(
	ctx context.Context,
	attr attributedDemandSessions,
	id string,
	ports []uint16,
) (map[uint16]sockdiag.AttributedListener, bool, error) {
	var pidErr error
	processes := func() ([]int, error) {
		pids, err := attr.sessionProcesses(ctx, id)
		pidErr = err
		return pids, err
	}
	verified, err := m.verifyListeners(ctx, processes, ports)
	if errors.Is(pidErr, worker.ErrCommandGone) {
		// The worker reaps the command before it records why it exited, and
		// that record can take a durable write. While the record is there or
		// coming, keep polling: the recorded exit, with its status, ends the
		// wait. A worker that is gone too will record nothing.
		if attr.exitRecordable(id) {
			return nil, false, nil
		}
		return nil, false, errors.New("command exited before listener attribution")
	}
	var fault sockdiag.ListenerFault
	if errors.As(err, &fault) {
		return nil, false, fault
	}
	if err != nil || len(verified) != len(ports) {
		return nil, false, nil //nolint:nilerr // transient non-fatal attribution error keeps polling until ReadyTimeout
	}
	return verified, true, nil
}

func verifyManagedRouteListeners(ctx context.Context, processes func() ([]int, error), ports []uint16) (map[uint16]sockdiag.AttributedListener, error) {
	out := make(map[uint16]sockdiag.AttributedListener, len(ports))
	for _, port := range ports {
		listener, err := sockdiag.VerifyManagedListeners(ctx, int(port), processes)
		if err != nil {
			return nil, fmt.Errorf("daemon: verify managed listener on port %d: %w", port, err)
		}
		out[port] = listener
	}
	return out, nil
}

func parseNumericPorts(ports []string) []uint16 {
	out := make([]uint16, 0, len(ports))
	for _, raw := range ports {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 65535 {
			continue
		}
		out = append(out, uint16(n))
	}
	return out
}

func (m *demandManager) allAccept(ctx context.Context, ports []string) bool {
	for _, port := range ports {
		if m.dial(ctx, net.JoinHostPort("127.0.0.1", port)) != nil {
			return false
		}
	}
	return true
}

func (m *demandManager) allAcceptVerified(ctx context.Context, ports []string, verified map[uint16]sockdiag.AttributedListener) bool {
	for _, port := range ports {
		addr := net.JoinHostPort("127.0.0.1", port)
		if num, err := strconv.Atoi(port); err == nil && num >= 1 && num <= 65535 {
			if listener, ok := verified[uint16(num)]; ok && listener.Address.IsValid() {
				addr = net.JoinHostPort(listener.Address.Addr().Unmap().String(), port)
			}
		}
		if m.dial(ctx, addr) != nil {
			return false
		}
	}
	return true
}

// startFailure builds the owner diagnostic. The failed transition logs it under
// a reference; waiting HTTP callers receive only a generic answer and that reference.
func (m *demandManager) startFailure(ctx context.Context, service meshserve.Service, id, reason string, stop bool) error {
	// A worker that accepts the request and never answers must not keep the
	// route starting forever.
	tailCtx, cancelTail := context.WithTimeout(ctx, demandOutputTimeout)
	tail := m.sessions.outputTail(tailCtx, id)
	cancelTail()
	// The cleanup runs on the daemon's lifetime. Shutdown admits no new kill:
	// the session is then left for the next daemon, still owned, never
	// assumed gone.
	ended := true
	if stop && !m.admit() {
		reason += "; not stopped because the daemon is shutting down"
		ended = false
	} else if stop {
		stopCtx, cancel := context.WithTimeout(m.ctx, demandStopTimeout)
		err := m.sessions.stopSession(stopCtx, id)
		cancel()
		m.finishPhase()
		m.logStop(service.Route(), id, causeReadiness, err)
		reason, ended = readinessCleanupReason(reason, err)
	}
	message := fmt.Sprintf("route %s did not start: %s (session %s, command %q)", service.Route(), reason, id, service.Demand.Command)
	if tail != "" {
		message += "\n\nlast output:\n" + tail
	}
	return demandFailure{summary: fmt.Sprintf("%s (session %s)", reason, id), message: message, ended: ended}
}

// readinessCleanupReason adds how stopping a session that never became
// ready went to the failure, and whether the session is known to be over.
func readinessCleanupReason(reason string, err error) (string, bool) {
	if err != nil {
		return reason + fmt.Sprintf("; stopping it failed: %v", err), false
	}
	return reason + "; stopped it", true
}

// demandFailure keeps the one-line summary `mesh serve ls` shows apart from
// the full diagnostic retained in the owner log and local control responses.
// ended records that the failed start's session is known to be over, which
// is what lets the route launch another.
type demandFailure struct {
	summary, message string
	ended            bool
}

func (f demandFailure) Error() string { return f.message }

func exitDescription(code *int) string {
	if code == nil {
		return "the session ended without an exit status"
	}
	return fmt.Sprintf("the command exited with status %d", *code)
}

func portList(ports []string) string {
	if len(ports) == 1 {
		return "port " + ports[0]
	}
	return "ports " + strings.Join(ports, ", ")
}

// lastLines keeps the end of a session's output as plain text: the last
// non-blank lines, each cut to a readable width.
func lastLines(text string, count, width int) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var lines []string
	for line := range strings.SplitSeq(text, "\n") {
		// A bare carriage return redraws the line; only what was left counts.
		if index := strings.LastIndexByte(line, '\r'); index >= 0 {
			line = line[index+1:]
		}
		line = strings.TrimRight(strings.ToValidUTF8(line, "?"), " \t")
		if line == "" {
			continue
		}
		if len(line) > width {
			cut := width
			for cut > 0 && !isRuneStart(line[cut]) {
				cut--
			}
			line = line[:cut] + "…"
		}
		lines = append(lines, line)
	}
	if len(lines) > count {
		lines = lines[len(lines)-count:]
	}
	return strings.Join(lines, "\n")
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
