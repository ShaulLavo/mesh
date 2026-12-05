//go:build !mesh_integration

package local

func configureFixtureSource(*Updater) {}

func configureFixtureTiming(*trialTiming)                {}
func configureFixtureService(*string, *string)           {}
func fixtureWatchPoint(string, string)                   {}
func fixtureTrialHealthPoint(string, *trialRecord) error { return nil }
