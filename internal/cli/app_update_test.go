package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appspkg "github.com/shaul/mesh/internal/apps"
)

func TestAppUpdateRequiresExplicitStaticSwitch(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "index.html")
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := Dependencies{AppRequest: func(_ context.Context, _ string, q appspkg.Request) (appspkg.Result, error) {
		if q.Action != appVerbInspect {
			t.Fatalf("unexpected upload: %s", q.Action)
		}
		return appspkg.Result{App: &appspkg.Record{ID: "7k3d", Kind: "server", Generation: 2}}, nil
	}}
	for _, args := range [][]string{
		{file},
		{file, "--expected-generation", "2"},
		{dir, "--static", "--run", "serve", "--port", "3000"},
	} {
		command := append([]string{"app", "update", "local", "7k3d"}, args...)
		_, _, err := executeCommand(t, deps, command...)
		if err == nil || !strings.Contains(err.Error(), "--static") {
			t.Fatalf("%v: expected guidance about --static, got %v", args, err)
		}
	}
}
