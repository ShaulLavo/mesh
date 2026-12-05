//go:build mesh_integration

package release

var updateFixtureCompatibility string

func configureFixtureBuild(build *Build) {
	switch updateFixtureCompatibility {
	case "schema":
		build.StateVersion++
	case "worker":
		build.WorkerProtocol++
	}
}
