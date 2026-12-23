package worker

import (
	"context"
	"log"

	"github.com/shaul/mesh/internal/userscope"
)

// IsolateSession moves this worker into its own systemd scope before it starts
// the session's command. Workers otherwise live in whatever unit launched them,
// usually mesh.service, and systemd-oomd kills a whole cgroup: one runaway
// session took every other session and the daemon with it. The scope stays in
// the launcher's slice, so a session started by mesh.service in app.slice stays
// in app.slice. Best effort; a host without a user manager keeps the old
// placement.
func IsolateSession(id string) {
	scope := userscope.Scope{Unit: sessionScopeUnit(id), Description: "Mesh session " + id}
	if err := userscope.Join(context.Background(), scope); err != nil {
		log.Printf("worker: %v", err)
	}
}

func sessionScopeUnit(id string) string {
	return "mesh-session-" + id + ".scope"
}
