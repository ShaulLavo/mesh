package cli

import (
	"testing"
	"time"
)

func TestBackKeepsCreationTimeOnlyForTheSameRemoteSession(t *testing.T) {
	for name, test := range map[string]struct {
		landed  string
		created time.Time
	}{
		"same session":    {landed: "7K3D", created: commandTestTime},
		"new replacement": {landed: "91AZ"},
	} {
		t.Run(name, func(t *testing.T) { testBackCreationTime(t, test.landed, test.created) })
	}
}

func testBackCreationTime(t *testing.T, landed string, created time.Time) {
	t.Helper()
	host := setupCommandTestHost(t)
	host.sessionID, host.recoverTo = "7K3D", landed
	if err := saveTerminalBinding("bound-tab", TerminalBinding{HostID: host.host.ID, SessionID: "7K3D", CreatedAt: commandTestTime}); err != nil {
		t.Fatal(err)
	}
	_, _, err := executeCommand(t, Dependencies{Terminal: fakeTerminal("bound-tab"), DialHost: host.dial, DialControl: host.dial}, "back", "--raw")
	if err != nil {
		t.Fatal(err)
	}
	if host.attached().SessionID != landed {
		t.Fatalf("back attached %#v, want %s", host.attached(), landed)
	}
	binding, found := loadTerminalBinding("bound-tab")
	if !found || binding.SessionID != landed || !binding.CreatedAt.Equal(created) {
		t.Fatalf("binding after back = %+v, want %s created %s", binding, landed, created)
	}
	recycled := resolvedSession{host: &host.host, remote: sessionInfoFor("7K3D", commandTestTime.Add(time.Hour))}
	if landed == "7K3D" && bindingStillDescribes(binding, recycled) == nil {
		t.Fatal("a later session under the same ID passed the check")
	}
}
