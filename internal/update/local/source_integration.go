//go:build mesh_integration

package local

import (
	"net"
	"net/url"
	"os"
	"strings"
)

func configureFixtureSource(u *Updater) {
	base, err := url.Parse(os.Getenv("MESH_TEST_SIGNED_UPDATE_SERVER"))
	if err != nil || base.Scheme != "http" || base.User != nil || base.Port() == "" {
		return
	}
	ip := net.ParseIP(base.Hostname())
	if ip == nil || !ip.IsLoopback() || base.Path != "" || base.RawQuery != "" || base.Fragment != "" {
		return
	}
	prefix := strings.TrimSuffix(base.String(), "/")
	u.latestURL, u.assetBase = prefix+"/latest", prefix+"/download/"
}
