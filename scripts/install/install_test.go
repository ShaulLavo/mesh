package install

import (
	"encoding/xml"
	"strings"
	"testing"
)

type plistEntry struct {
	XMLName xml.Name
	Value   string `xml:",chardata"`
}

type plistDocument struct {
	Dict struct {
		Entries []plistEntry `xml:",any"`
	} `xml:"dict"`
}

func plistTopLevelString(t *testing.T, content, key string) (string, bool) {
	t.Helper()
	var doc plistDocument
	if err := xml.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatalf("parse launchd plist: %v\n%s", err, content)
	}
	if len(doc.Dict.Entries)%2 != 0 {
		t.Fatalf("launchd plist dict has odd entry count %d:\n%s", len(doc.Dict.Entries), content)
	}
	for i := 0; i < len(doc.Dict.Entries); i += 2 {
		k, v := doc.Dict.Entries[i], doc.Dict.Entries[i+1]
		if k.XMLName.Local != "key" {
			t.Fatalf("launchd plist dict entry %d is <%s>, want <key>:\n%s", i, k.XMLName.Local, content)
		}
		if k.Value == key && v.XMLName.Local == "string" {
			return v.Value, true
		}
	}
	return "", false
}

func TestRenderServiceDarwinUsesInteractiveProcessType(t *testing.T) {
	t.Parallel()

	service, err := RenderService("darwin", ServiceOptions{
		DaemonPort:    7337,
		SSHPort:       2222,
		WebSocketPath: "/mesh",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := plistTopLevelString(t, service, "ProcessType")
	if !ok || got != "Interactive" {
		t.Fatalf("launchd plist ProcessType = %q (present=%t), want %q:\n%s", got, ok, "Interactive", service)
	}
}

func TestRenderServicePreservesDetachedWorkers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		goos string
		want string
	}{
		{goos: "linux", want: "KillMode=process"},
		{goos: "darwin", want: "<key>AbandonProcessGroup</key>\n\t<true/>"},
	}
	for _, tt := range tests {
		t.Run(tt.goos, func(t *testing.T) {
			service, err := RenderService(tt.goos, ServiceOptions{
				DaemonPort:    7337,
				SSHPort:       2222,
				WebSocketPath: "/mesh",
			})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(service, "@MESH_") {
				t.Fatalf("service contains unresolved token:\n%s", service)
			}
			if !strings.Contains(service, tt.want) {
				t.Fatalf("service does not contain %q:\n%s", tt.want, service)
			}
		})
	}
}

func TestRenderServiceRejectsInjectedLine(t *testing.T) {
	t.Parallel()

	_, err := RenderService("linux", ServiceOptions{
		DaemonPort:    7337,
		SSHPort:       2222,
		WebSocketPath: "/mesh\nExecStart=/bin/false",
	})
	if err == nil {
		t.Fatal("RenderService() accepted a newline")
	}
}

func TestLaunchdNativePathsDoNotContainShellVariables(t *testing.T) {
	t.Parallel()

	service, err := RenderService("darwin", ServiceOptions{DaemonPort: 7337, SSHPort: 2222, WebSocketPath: "/mesh"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"StandardOutPath", "StandardErrorPath"} {
		if strings.Contains(service, "<key>"+key+"</key>") {
			t.Fatalf("launchd service uses native %s, which cannot expand ${HOME}:\n%s", key, service)
		}
	}
}

func TestLinuxInstallerVerifiesFullLingeringProperty(t *testing.T) {
	t.Parallel()

	script, ok := Script("linux")
	if !ok {
		t.Fatal("Linux installer is missing")
	}
	if !strings.Contains(script, `loginctl show-user "$remote_user" --property=Linger`) || !strings.Contains(script, `[ "$linger" = Linger=yes ]`) || strings.Contains(script, "--property=Linger --value") {
		t.Fatalf("Linux installer does not verify Linger=yes:\n%s", script)
	}
}
