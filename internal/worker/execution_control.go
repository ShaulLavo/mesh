package worker

import (
	"net"
	"syscall"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

func (w *Worker) executionControl(conn net.Conn, req protocol.Control) {
	response := protocol.Control{Type: protocol.TypeOK, RequestID: req.RequestID, SessionID: w.cfg.ID, Instance: req.Instance}
	if !w.exactExecution(req) {
		response.Type = protocol.TypeError
		response.ErrorCode = protocol.ErrorCodeInstanceMismatch
		response.Message = "execution instance does not match"
		_ = protocol.NewWriter(conn).WriteControlMsg(response)
		return
	}
	kill := req.Type == protocol.TypeExecutionKill
	if kill {
		w.mu.Lock()
		waiting := !w.finished
		if waiting {
			w.killResponders.Add(1)
		}
		w.mu.Unlock()
		if waiting {
			defer w.killResponders.Done()
		}
	}
	delivery, err := w.deliverProcessSignal(req.Instance, req.Signal, kill, syscall.Kill)
	response.ExecutionDelivery = delivery
	if err != nil {
		response.Type = protocol.TypeError
		response.Message = err.Error()
	}
	if err == nil && kill && delivery == deliverySent {
		if w.pipe == nil {
			w.kill()
		} else {
			w.escalatePipe(req.Instance)
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(attachmentWriteTimeout))
	_ = protocol.NewWriter(conn).WriteControlMsg(response)
}

// escalatePipe returns once the leader has exited. It does not wait for the
// drain: the reply must not depend on how fast the capture commits, and the
// unreaped leader still fences its process group until the drain ends.
func (w *Worker) escalatePipe(instance string) {
	if w.awaitChildEnd(killGrace) {
		return
	}
	_, _ = w.deliverSignal(instance, "kill")
	w.awaitChildEnd(0)
}
