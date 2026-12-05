package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/update/local"
)

func updateWatch(args []string) error {
	if len(args) == 1 && args[0] == "--resume" {
		return resumeUpdateWatch()
	}
	if err := local.WatchEntry(args); err != nil {
		return fmt.Errorf("watch Mesh update: %w", err)
	}
	return nil
}

func resumeUpdateWatch() error {
	state, err := paths.StateDirPath()
	if err != nil {
		return fmt.Errorf("locate Mesh update state: %w", err)
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate Mesh executable: %w", err)
	}
	managed, err := local.ManagedExecutable(executable)
	if err != nil {
		return fmt.Errorf("locate managed Mesh executable: %w", err)
	}
	if managed == "" {
		return nil
	}
	if err := local.Resume(state, managed); err != nil {
		return fmt.Errorf("resume Mesh update watcher: %w", err)
	}
	return nil
}

func installLocked(args []string) error {
	if len(args) < 3 {
		return errors.New("locked installer requires binary, state and expected digest arguments")
	}
	state := args[1]
	if state == "" {
		var err error
		state, err = paths.StateDirPath()
		if err != nil {
			return fmt.Errorf("locate Mesh install state: %w", err)
		}
	}
	if err := local.InstallLocked(args[0], state, args[2], args[3:]); err != nil {
		return fmt.Errorf("install Mesh: %w", err)
	}
	return nil
}
