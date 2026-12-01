//go:build !linux && !darwin

package apps

func availableDataBytes(string) (uint64, error) { return minimumAppFreeBytes, nil }
func validateDataMount(string, string) error    { return nil }
