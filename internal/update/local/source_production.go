//go:build !mesh_integration

package local

import "time"

func configureFixtureSource(*Updater) {}

func configureFixtureTiming(*trialTiming)            {}
func configureFixtureService(*string, *string)       {}
func fixtureWatchPoint(string, string) time.Duration { return 0 }
