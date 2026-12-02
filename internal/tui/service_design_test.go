package tui

import "testing"

func TestServedWebsiteDesignSpace(t *testing.T) {
	requireDesignComparison(t, "Served-website picker comparison", []string{
		"A keeps full URLs in the host view and takes rows from the screen preview. CHOSEN.",
		"B preserves preview height, but makes both session labels and URLs too narrow.",
		"C fits every field, but hides websites behind another mode.",
	}, [3]designSketch{
		{name: "A: inline section", lines: inlineServicesSketch()},
		{name: "B: split row", lines: splitServicesSketch()},
		{name: "C: separate tab", lines: tabbedServicesSketch()},
	})
}

func inlineServicesSketch() []string {
	return []string{
		" mesh / pc · pc.tail.example              online · 2 active · 2 served",
		" Choose a session, or start another one.",
		"",
		" > mesh · claude  detached · output 12s ago · 7K3D",
		"   site · npm     in use   · output 2s ago  · 91AZ",
		"",
		" served websites",
		"   healthy    https://pc.mesh.mesh.test/blog",
		"   unhealthy  https://status.mesh.test/api",
		"",
		" ┌─ mesh · claude  7K3D ─────────────────────────────────────────────────────┐",
		" │ current path  /home/shaul/src/mesh                                        │",
		" │ launched      claude --dangerously-skip-permissions                       │",
		" │ foreground    claude  ·  title mesh                                       │",
		" │ activity      detached  ·  output 12s ago  ·  started 4m ago              │",
		" │ screen        live                                                        │",
		" │ $ go test ./...                                                            │",
		" │ ok                                                                          │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" └─────────────────────────────────────────────────────────────────────────────┘",
		" ↑/↓  enter attach  space screen  n new  r resume  k kill  x rm  esc hosts",
	}
}

func splitServicesSketch() []string {
	return []string{
		" mesh / pc · pc.tail.example              online · 2 active · 2 served",
		" Choose a session, or start another one.",
		"",
		" SESSIONS                              SERVED WEBSITES",
		" > mesh · claude  detached · 7K3D      healthy https://pc.mesh.mesh.test/...",
		"   site · npm     in use   · 91AZ      unhealthy https://status.mesh.test/...",
		"",
		" ┌─ mesh · claude  7K3D ─────────────────────────────────────────────────────┐",
		" │ current path  /home/shaul/src/mesh                                        │",
		" │ launched      claude --dangerously-skip-permissions                       │",
		" │ foreground    claude  ·  title mesh                                       │",
		" │ activity      detached  ·  output 12s ago  ·  started 4m ago              │",
		" │ screen        live                                                        │",
		" │ $ go test ./...                                                            │",
		" │ ok                                                                          │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" └─────────────────────────────────────────────────────────────────────────────┘",
		" ↑/↓  enter attach  space screen  n new  r resume  k kill  x rm  esc hosts",
	}
}

func tabbedServicesSketch() []string {
	return []string{
		" mesh / pc · pc.tail.example              online · 2 active · 2 served",
		" [sessions]  served websites",
		"",
		" > mesh · claude  detached · output 12s ago · 7K3D",
		"   site · npm     in use   · output 2s ago  · 91AZ",
		"",
		" ┌─ mesh · claude  7K3D ─────────────────────────────────────────────────────┐",
		" │ current path  /home/shaul/src/mesh                                        │",
		" │ launched      claude --dangerously-skip-permissions                       │",
		" │ foreground    claude  ·  title mesh                                       │",
		" │ activity      detached  ·  output 12s ago  ·  started 4m ago              │",
		" │ screen        live                                                        │",
		" │ $ go test ./...                                                            │",
		" │ ok                                                                          │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" │                                                                             │",
		" └─────────────────────────────────────────────────────────────────────────────┘",
		" tab websites  ↑/↓ move  enter attach  space screen  esc hosts",
	}
}
