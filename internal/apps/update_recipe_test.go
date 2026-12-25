package apps

import (
	"errors"
	"slices"
	"testing"
)

func TestUpdateKeepsServerRecipeAcrossRestartAndRetry(t *testing.T) {
	f := newUnifiedFixture(t)
	u, d := f.uploadFiles(t, map[string]string{"app.txt": "v1"})
	create := Request{Action: "create", Kind: kindServer, Command: "serve", Port: 18080,
		Env: []string{"MODE=isolated"}, UploadID: u, Digest: d}
	created, err := f.holder.Handle(t.Context(), create)
	if err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	u, d = f.uploadFiles(t, map[string]string{"app.txt": "v2"})
	token, err := RandomToken()
	if err != nil {
		t.Fatal(err)
	}
	update := Request{Action: "update", ID: created.App.ID, Kind: KeepKind, UploadID: u, Digest: d,
		ExpectedGeneration: created.App.Generation, RequestToken: token}
	var launches int
	f.workers.failStart = func(_ string, spec ServerSpec) error {
		launches++
		if spec.Command != create.Command || spec.Port != create.Port || !slices.Contains(spec.Env, create.Env[0]) {
			t.Errorf("updated server lost its recipe: %+v", spec)
		}
		return nil
	}
	for range 2 {
		got, err := f.holder.Handle(t.Context(), update)
		if err != nil || got.App == nil || got.App.Kind != kindServer || got.App.Generation != created.App.Generation+1 {
			t.Fatalf("update = %+v, %v", got, err)
		}
	}
	if launches != 1 {
		t.Fatalf("started server %d times", launches)
	}
	update.Kind = kindStatic
	if _, err := f.holder.Handle(t.Context(), update); !errors.Is(err, ErrRequestConflict) {
		t.Fatalf("reusing token to switch to static: %v", err)
	}
	update.RequestToken = ""
	if _, err := f.holder.Handle(t.Context(), update); !errors.Is(err, ErrRequestConflict) {
		t.Fatalf("reusing upload to switch to static: %v", err)
	}
}
